// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import (
	"fmt"
	"sort"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
)

const (
	TrapUnreachable     = 2
	TrapDivideByZero    = 3
	TrapIntegerOverflow = 4
	integerBudget       = 16384
	maxTableEntries     = 1024
)

type integerSummary struct {
	maxStack         int
	context          bool
	calls            int
	tableBridgeBytes int
	importTails      int
}
type integerControl struct {
	base                           int
	kind                           byte
	params, results                []bool
	paramRefs, resultRefs          []bool
	entry, then, incoming, hasElse bool
	unreachable                    bool // current typing floor, independent of machine reachability
	start, falseSite               int
	sites                          []int
}
type integerTrap struct {
	site, code int
	sourcePC   uint32
}
type integerEmitter struct {
	customSpillOffsets []int32
	expressions        shared.ExpressionTape
	target
	traps                          []integerTrap
	calls                          []directCall
	propagate                      []int
	frameBytes                     int
	gcFrameRoots                   *shared.GCFrameRootPlan
	gcOperandRoots                 *wasm.CollectorOperandRoots
	gcOperandStride                int
	gcDeadAllocations, gcDeadCalls uint32
	exception                      *exceptionFrame
}

// recordGCFrameCallsite publishes the caller-frame roots visible while a
// direct callee owns execution. Locals use their canonical homes and retained
// operands below the consumed argument vector use canonical spill homes.
func (f *integerEmitter) recordGCFrameCallsite(returnOffset int, hiddenRefs []bool) {
	f.recordGCFrameCallsiteAdjusted(returnOffset, 0, hiddenRefs)
}

// recordGCFrameCallsiteAdjusted describes a call whose callee returns through
// a bounded bridge allocation before reaching the Wasm caller frame. The
// return PC still belongs to this function image; stackAdjust skips the bridge
// so the runtime walker resumes at the caller's canonical frame homes.
func (f *integerEmitter) recordGCFrameCallsiteAdjusted(returnOffset int, stackAdjust uint32, hiddenRefs []bool) {
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return
	}
	site := plan.CallsiteCount()
	if site >= plan.CallMaskCount() || returnOffset <= 0 {
		plan.Exact = false
		return
	}
	offsets := make([]uint32, 0, len(plan.Locals)+len(hiddenRefs)+len(plan.FixedOffsets()))
	offsets = append(offsets, plan.FixedOffsets()...)
	if !plan.VisitLiveLocals(site, true, func(root int) {
		offsets = append(offsets, plan.Locals[root].Offset)
	}) {
		plan.Exact = false
		return
	}
	if !f.referenceOperandOffsets(hiddenRefs, f.sourcePC, func(off uint32) { offsets = append(offsets, off) }) {
		plan.Exact = false
		return
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
	for i, off := range offsets {
		if off%8 != 0 || f.frameBytes < 8 || uint64(shared.GCFrameRootOffset(off)) > uint64(f.frameBytes-8) || i != 0 && off == offsets[i-1] {
			plan.Exact = false
			return
		}
	}
	plan.RecordCallsite(uint32(returnOffset), stackAdjust, offsets)
}

// recordGCFrameSafepoint snapshots the exact local and hidden operand roots
// visible while a parked allocating helper owns execution. Integer lowering
// already keeps every local and operand in its canonical frame home, so unlike
// the register backends it does not need a materialization pass here.
func (f *integerEmitter) recordGCFrameSafepoint(hiddenRefs []bool) uint32 {
	return f.recordGCFrameSafepointAt(hiddenRefs, f.sourcePC)
}

func (f *integerEmitter) recordGCFrameSafepointAt(hiddenRefs []bool, pc uint32) uint32 {
	plan := f.gcFrameRoots
	if plan == nil || !plan.Candidate {
		return 0
	}
	id := plan.SafepointBase + uint32(plan.SafepointCount()+1)
	if id == 0 || id > shared.GCSafepointIDMax {
		plan.Exact = false
		return 0
	}
	site := plan.SafepointCount()
	if site >= plan.AllocationMaskCount() {
		plan.Exact = false
		return id
	}
	builder := plan.BeginSafepoint()
	if !plan.VisitLiveLocals(site, false, func(root int) {
		builder.AppendOffset(plan.Locals[root].Offset)
	}) {
		builder.Abort()
		plan.Exact = false
		return id
	}
	if !f.referenceOperandOffsets(hiddenRefs, pc, func(off uint32) { builder.AppendOffset(off) }) {
		builder.Abort()
		plan.Exact = false
		return id
	}
	for _, off := range plan.FixedOffsets() {
		builder.AppendOffset(off)
	}
	offsets, ok := builder.Offsets()
	if !ok {
		builder.Abort()
		plan.Exact = false
		return id
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
	for _, off := range offsets {
		if off%8 != 0 || f.frameBytes < 8 || uint64(shared.GCFrameRootOffset(off)) > uint64(f.frameBytes-8) {
			builder.Abort()
			plan.Exact = false
			return id
		}
	}
	// Locals and hidden operands can intentionally name the same canonical home
	// only in malformed producer input. Reject duplicates instead of publishing
	// an ambiguous root vector.
	for i := 1; i < len(offsets); i++ {
		if offsets[i] == offsets[i-1] {
			builder.Abort()
			plan.Exact = false
			return id
		}
	}
	if !builder.Commit() {
		builder.Abort()
		plan.Exact = false
	}
	return id
}

// The separate fallback uses fixed temporary registers and canonical operand
// slots, not shared value identities or a second register allocator. One walker
// performs complete pre-emission admission and then lowering of the same bytes.
func walkInteger(fn *wasm.Func, ft *wasm.CompType, state *moduleState, emit *integerEmitter) (integerSummary, error) {
	floating := state != nil && state.production
	exceptionMode := state != nil && state.exceptionModule != nil
	if fn == nil {
		return integerSummary{}, unsupported("missing integer function")
	}
	profile := memoryProfile{}
	referenceTypes := internalReferenceTypes{}
	if state != nil {
		referenceTypes.exception = exceptionMode
		if len(state.types) > MaxTypeDeclarations && !(state.production && state.foreignTableCalls) {
			return integerSummary{}, unsupported("integer control type directory bound")
		}
		profile = makeMemoryProfile(state.memories, state.indexedMemories)
		referenceTypes.publicReferences = state.publicReferences
		referenceTypes.scalar = state.types
		if state.sourceFunctions != nil {
			referenceTypes.sourceDirectory = *state.sourceFunctions
		}
		referenceTypes.rootedDirectory = state.recTypeDir
		referenceTypes.declarationExtern = state.declarationExternRefs
		referenceTypes.executionExtern = state.core3RefIsNullExecution
		referenceTypes.declarationNonNullExtern = state.declarationNonnullRefs
		referenceTypes.publicReferenceCarriers = state.publicReferenceCarriers
		referenceTypes.i31 = state.i31Core
		referenceTypes.gcArrayFixedOfficial = state.gcArrayFixedOfficial
		referenceTypes.gcArrayPackedData = state.gcArrayPackedData
		referenceTypes.gcArrayReference = state.gcArrayReference
		referenceTypes.gcArrayInitElem = state.gcArrayInitElem
		referenceTypes.gcArrayInitData = state.gcArrayInitData
		referenceTypes.gcArrayFill = state.gcArrayFill
		referenceTypes.gcArrayCopy = state.gcArrayCopy
		referenceTypes.gcStructNull = state.gcStructNull
		referenceTypes.gcStructMutation = state.gcStructMutation
		referenceTypes.gcRefTestTable = state.gcRefTestTable
		referenceTypes.gcRefTestConcrete = state.gcRefTestConcrete
		referenceTypes.gcRefTestAbstract = state.gcRefTestAbstract
		referenceTypes.gcBrOnCastNullability = state.gcBrOnCastNullability
		referenceTypes.gcStructPacked = state.gcStructPacked
		referenceTypes.gcStructBasic = state.gcStructBasic
		referenceTypes.gcTypeSubtypingRecursiveFunctions = state.gcTypeSubtypingRecursiveFunctions
		referenceTypes.gcTypeSubtypingRefFuncGlobals = state.gcTypeSubtypingRefFuncGlobals
		referenceTypes.gcTypeSubtypingRuntimeCallCast = state.gcTypeSubtypingRuntimeCallCast
		referenceTypes.gcTypeSubtypingFinalityCallCast = state.gcTypeSubtypingFinalityCallCast
		referenceTypes.gcTypeSubtypingRefTestSingle = state.gcTypeSubtypingRefTestSingle
		referenceTypes.gcTypeSubtypingRefTestVariant = state.gcTypeSubtypingRefTestVariant
		referenceTypes.gcTypeSubtypingDuplicateRecursive = state.gcTypeSubtypingDuplicateRecursive
		referenceTypes.gcRootedScalar = state.gcRootedScalar
	}
	localCount, err := integerLocalCount(fn, ft, state != nil && state.production && state.foreignTableCalls)
	if err != nil {
		return integerSummary{}, err
	}
	var localStorage [512]bool
	locals, localRefs := localStorage[:256], localStorage[256:]
	if localCount > 256 {
		storage := make([]bool, 2*localCount)
		locals, localRefs = storage[:localCount], storage[localCount:]
	}
	privateRefs := floating && (exceptionMode || state.ownedTable || state.importReferences || state.gcRootedScalar || state.i31Core || state.gcTypeSubtypingRefFuncGlobals || state.gcTypeSubtypingRefTestSingle || state.gcTypeSubtypingDuplicateRecursive)
	functionRefs := state != nil && (state.referenceFunctions || exceptionMode)
	i31Refs := state != nil && state.i31Core
	if functionRefs {
		typedFunctionRefs := state.referenceCalls || state.gcTypeSubtypingRefFuncGlobals || state.gcTypeSubtypingRefTestSingle && (state.gcTypeSubtypingRefTestVariant == 6 || state.gcTypeSubtypingRefTestVariant == 7) || state.gcTypeSubtypingDuplicateRecursive
		if !privateRefs || state.importedFunctions < 0 || state.importedFunctions > MaxFunctionImports || state.importedFunctions > len(state.functions) || state.dynamicTailCalls && (!state.localTailCalls || !state.importTailCalls || !state.foreignTableCalls) {
			return integerSummary{}, unsupported("private reference functions require same-image direct calls")
		}
		if len(state.functions) > MaxModuleFunctions {
			return integerSummary{}, unsupported("private reference function directory bound")
		}
		if !state.referenceDirectoryAdmitted {
			for i, sig := range state.functions {
				if i < state.importedFunctions && !state.publicReferences && !(state.publicReferenceCarriers && publicReferenceCarrierTarget(sig.signature)) {
					if err := integerNumericSignature(sig.signature, floating); err != nil {
						return integerSummary{}, err
					}
				}
				if _, _, err := admitDeclaredControlSignature(sig.signature, referenceTypes, true, typedFunctionRefs, false); err != nil {
					return integerSummary{}, err
				}
			}
		}

		if _, _, err := admitDeclaredControlSignature(ft, referenceTypes, true, typedFunctionRefs, false); err != nil {
			return integerSummary{}, err
		}
	} else if i31Refs || exceptionMode {
		if _, _, err := admitDeclaredControlSignature(ft, referenceTypes, true, true, false); err != nil {
			return integerSummary{}, err
		}
	} else if err := integerNumericSignature(ft, floating); err != nil {
		return integerSummary{}, err
	}

	// Public ref.func bodies use the existing instance descriptor directory;
	// they do not require a table or a reference-valued global.
	descriptorRefs := privateRefs
	nlocals := len(ft.Params)
	for i, t := range ft.Params {
		localRefs[i] = (functionRefs || i31Refs || exceptionMode) && t.Kind() == wasm.ValRef
		locals[i] = scalarWide(t) || localRefs[i]
	}
	for _, run := range fn.Locals.Runs {
		arrayLocalRef := state != nil && (state.gcArrayLocal || state.gcArrayUniform || state.gcArrayFixedLocal) && wasm.EqualValType(run.Type, wasm.RefVal(wasm.Ref(true, wasm.IndexedHeap(wasm.TypeIdx{Index: 0}), false)))
		if run.Count != 0 && !scalarType(run.Type, floating) && !(privateRefs && internalFunctionReferenceWithTypes(run.Type, state.referenceCalls, referenceTypes)) && !arrayLocalRef {
			return integerSummary{}, unsupported("noninteger local")
		}
		if int(run.Count) > len(locals)-nlocals {
			return integerSummary{}, unsupported("local bound")
		}
		for i := uint32(0); i < run.Count; i++ {
			localRefs[nlocals] = internalFunctionReferenceWithTypes(run.Type, true, referenceTypes) || arrayLocalRef
			locals[nlocals] = scalarWide(run.Type) || localRefs[nlocals]
			nlocals++
		}
	}
	const privateBodyLimit = 64 << 10
	bodyLimit := privateBodyLimit
	if state != nil && state.integerSourceLimit != 0 {
		bodyLimit = state.integerSourceLimit
	}
	bodyBytes := len(fn.BodyBytes)
	if bodyBytes == 0 || bodyBytes > bodyLimit {
		return integerSummary{}, unsupported("integer body bound")
	}
	workLimit := integerBudget
	if bodyBytes > privateBodyLimit {
		// Bound weighted work in proportion to the admitted source. Branch
		// labels and transfers can cost more than their encoded bytes.
		workLimit = 4 * bodyBytes
	}
	var stack [512]bool
	var stackRefs [512]bool
	// Unreachable untyped selects may produce a value whose carrier class is
	// still polymorphic. Keep it distinct from a known i32 until a typed use.
	var stackUnknown [512]bool
	var ctrlStorage [1 + maxControlNesting]integerControl
	ctrl := ctrlStorage[:]
	var rootTypes [512]bool
	rootResults, rootRefs := rootTypes[:256:256], rootTypes[256:]
	for j, t := range ft.Results {
		rootRefs[j] = (functionRefs || i31Refs || exceptionMode) && t.Kind() == wasm.ValRef
		rootResults[j] = scalarWide(t) || rootRefs[j]
	}
	var inlineResults = [2][1]bool{{false}, {true}}
	var inlineReference = [1]bool{true}
	ctrl[0] = integerControl{kind: 0xff, results: rootResults[:len(ft.Results)], resultRefs: rootRefs[:len(ft.Results)], entry: true}
	depth, h, peak, budget := 1, 0, 0, nlocals
	live := true
	contextUsed := false
	callCount := 0
	refTestCount := 0
	tableBridgeBytes := 0
	importTails := 0
	var exceptionControls map[int]*exceptionControl
	nextExceptionRoot := 0
	if exceptionMode {
		exceptionControls = make(map[int]*exceptionControl)
	}
	popAny := func() (bool, bool, error) {
		if h <= ctrl[depth-1].base {
			if !live {
				return false, false, nil
			}
			return false, false, fmt.Errorf("rv64: validated operand stack underflow")
		}
		h--
		return stack[h], stackRefs[h], nil
	}
	popClass := func(reference bool) (bool, error) {
		wide, ref, err := popAny()
		if err == nil && live && ref != reference {
			return false, unsupported("private reference carrier class")
		}
		return wide, err
	}
	pop := func() (bool, error) { return popClass(false) }
	popWidth := func(wide bool) error {
		w, err := pop()
		if err == nil && live && w != wide {
			return unsupported("memory operand width")
		}
		return err
	}
	push := func(w bool) error {
		if h >= len(stack) {
			return unsupported("integer operand bound")
		}
		stack[h] = w
		stackRefs[h] = false
		stackUnknown[h] = false
		h++
		peak = max(peak, h)
		return nil
	}
	pushReference := func() error {
		if err := push(true); err != nil {
			return err
		}
		stackRefs[h-1] = true
		return nil
	}
	// Match against the current typing floor, never the target label's lower
	// base. Missing values are legal only in this frame's explicit dead region.
	match := func(values, references []bool, exact, refine bool) error {
		floor := ctrl[depth-1].base
		missing := max(0, len(values)-(h-floor))
		if missing != 0 && !ctrl[depth-1].unreachable || h+missing > len(stack) {
			return unsupported("integer control operand bound/underflow")
		}
		if exact && h+missing != floor+len(values) {
			return unsupported("integer control result stack")
		}
		for i, wide := range values {
			at := h - len(values) + i
			ref := len(references) != 0 && references[i]
			if at >= floor && !stackUnknown[at] && (stack[at] != wide || stackRefs[at] != ref) {
				return unsupported("integer control carrier class")
			}
		}
		if !refine {
			return nil
		}
		if missing != 0 {
			copy(stack[floor+missing:h+missing], stack[floor:h])
			copy(stackRefs[floor+missing:h+missing], stackRefs[floor:h])
			copy(stackUnknown[floor+missing:h+missing], stackUnknown[floor:h])
			h += missing
		}
		for i, wide := range values {
			at := h - len(values) + i
			stack[at], stackRefs[at], stackUnknown[at] = wide, len(references) != 0 && references[i], false
		}
		return nil
	}
	condition := func() error {
		if err := match(inlineResults[0][:], nil, false, true); err != nil {
			return err
		}
		h--
		return nil
	}
	position := func() int {
		if emit == nil {
			return 0
		}
		return emit.Position()
	}
	patch := func(site, pos int) error {
		if emit == nil {
			return nil
		}
		return emit.Patch(site, pos)
	}
	branch := func(label uint32, retainPayload bool) error {
		if int(label) >= depth {
			return fmt.Errorf("rv64: invalid validated label")
		}
		fr := &ctrl[depth-1-int(label)]
		values, references := fr.results, fr.resultRefs
		if fr.kind == 0x03 {
			values, references = fr.params, fr.paramRefs
		}
		if err := match(values, references, false, retainPayload); err != nil {
			return err
		}
		budget += len(values)
		if budget > workLimit {
			return unsupported("integer branch transfer budget")
		}
		if !live {
			return nil
		}
		if h-len(values) < fr.base {
			return fmt.Errorf("rv64: missing validated branch values")
		}
		if emit != nil {
			// Destinations are at or below sources; forward copying is safe for
			// overlapping vectors. Keep br_table's index in X5 intact.
			for j, wide := range values {
				emit.Load(7, emit.SpillOffset(h-len(values)+j), wide)
				emit.Store(emit.SpillOffset(fr.base+j), 7, wide)
			}
		}
		if emit != nil {
			emit.restoreExceptionHandlers(depth - 1 - int(label))
			site := emit.Jump()
			if fr.kind == 0x03 {
				if err := patch(site, fr.start); err != nil {
					return err
				}
			} else {
				fr.sites = append(fr.sites, site)
			}
		}
		if fr.kind != 0x03 {
			fr.incoming = true
		}
		return nil
	}
	r := wasm.ReaderFrom(fn.BodyBytes)
	useExpressions := emit != nil && !profileEnabled
	var spillHome func(int) int32
	if useExpressions {
		spillHome = emit.SpillOffset
	}
	for depth > 0 {
		if emit != nil && emit.mode.production {
			emit.sourcePC = uint32(fn.LocalDeclBytes) + uint32(r.Offset())
			emit.profileOpcode(emit.sourcePC)
		}
		op, err := r.Byte()
		if err != nil {
			return integerSummary{}, err
		}
		if useExpressions && live {
			emit.startExpressionInstruction(op, spillHome, false)
		}
		if !live && emit != nil && emit.gcFrameRoots != nil {
			// Source masks are conservative and include syntactic dead sites.
			// Account for those sites explicitly; every remaining site must
			// publish a native map. Operand roots still use the exact live PC.
			probe := r
			var dead wasm.InstructionImmediate
			if err := profile.classifier.ClassifyInto(&probe, op, &dead); err != nil {
				return integerSummary{}, err
			}
			if !emit.gcFrameRoots.Conservative {
				return integerSummary{}, unsupported("dead GC sites require conservative local masks")
			}
			switch dead.Kind {
			case wasm.InstrCall:
				inline := false
				if emit.mode.customInstructions != nil {
					_, inline = emit.mode.customInstructions.instructions[dead.Index]
				}
				if !inline {
					emit.gcDeadCalls++
				}
			case wasm.InstrCallRef, wasm.InstrCallIndirect:
				emit.gcDeadCalls++
			}
			if op == 0xfb {
				switch dead.Subopcode {
				case 0, 1, 6, 7, 8, 9, 10, 26, 27:
					emit.gcDeadAllocations++
				}
			}
			if wasm.OpaqueStorageMutation(emit.mode.tableModuleSource, dead.Kind, dead.Index, dead.Index2) {
				emit.gcDeadAllocations++
			}
		}
		if bodyBytes > privateBodyLimit && emit != nil && emit.Position() >= MaxCodeBytes {
			return integerSummary{}, unsupported("integer function image bound")
		}
		budget++
		if budget > workLimit {
			return integerSummary{}, unsupported("integer instruction/label budget")
		}
		switch op {
		case 0x00:
			if live && emit != nil {
				emit.trap(TrapUnreachable, emit.Jump())
			}
			live = false
			ctrl[depth-1].unreachable = true
			h = ctrl[depth-1].base
		case 0x01:
		case 0x02, 0x03, 0x04, 0x1f:
			if op == 0x1f && !exceptionMode {
				return integerSummary{}, unsupported("try_table without EH source proof")
			}
			bt, e := internalReferenceBlockType(&r, privateRefs && state.referenceCalls, referenceTypes)
			if e != nil {
				return integerSummary{}, e
			}
			var params, results, paramRefs, resultRefs []bool
			switch bt {
			case -64: // empty
			case -1:
				results = inlineResults[0][:]
			case -2:
				results = inlineResults[1][:]
			case -16: // nullable abstract funcref, an internal full-width carrier
				if !privateRefs {
					return integerSummary{}, unsupported("reference block without table profile")
				}
				results, resultRefs = inlineResults[1][:], inlineReference[:]
			case -3, -4:
				if !floating {
					return integerSummary{}, unsupported("FP block outside production")
				}
				if bt == -3 {
					results = inlineResults[0][:]
				} else {
					results = inlineResults[1][:]
				}
			default:
				if bt < 0 || state == nil || bt >= int64(len(state.types)) {
					return integerSummary{}, unsupported("noninteger block signature")
				}
				params, results, paramRefs, resultRefs, e = integerControlSignature(state.types[bt], referenceTypes, privateRefs, privateRefs && state.referenceCalls, floating, &budget, workLimit)
				if e != nil {
					return integerSummary{}, e
				}
			}
			if bt < 0 {
				budget += len(params) + len(results)
			}
			if budget > workLimit {
				return integerSummary{}, unsupported("integer control signature budget")
			}
			if depth == len(ctrl) {
				if len(ctrl) >= integerBudget+1 {
					return integerSummary{}, unsupported("integer control bound")
				}
				n := min(len(ctrl)*2, integerBudget+1)
				grown := make([]integerControl, n)
				copy(grown, ctrl)
				ctrl = grown
			}
			if op == 0x04 {
				if e = condition(); e != nil {
					return integerSummary{}, e
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), false)
				}
			}
			if e = match(params, paramRefs, false, true); e != nil {
				return integerSummary{}, e
			}
			h -= len(params)
			fr := integerControl{base: h, kind: op, params: params, results: results, paramRefs: paramRefs, resultRefs: resultRefs, entry: live, start: position(), falseSite: -1}
			if op == 0x1f {
				control, e := parseExceptionCatches(&r, state.exceptionModule, depth, &nextExceptionRoot)
				if e != nil {
					return integerSummary{}, e
				}
				for _, clause := range control.clauses {
					target := &ctrl[clause.target]
					values, references := target.results, target.resultRefs
					if target.kind == 0x03 {
						values, references = target.params, target.paramRefs
					}
					arity := len(clause.payload)
					if clause.root >= 0 {
						arity++
					}
					if arity != len(values) {
						return integerSummary{}, unsupported("exception catch payload arity")
					}
					for i, typ := range clause.payload {
						ref := typ.Kind() == wasm.ValRef
						if values[i] != (scalarWide(typ) || ref) || (len(references) != 0 && references[i]) != ref {
							return integerSummary{}, unsupported("exception catch payload carrier")
						}
					}
					if clause.root >= 0 && (!values[arity-1] || len(references) == 0 || !references[arity-1]) {
						return integerSummary{}, unsupported("exception catch_ref carrier")
					}
					if live && target.kind != 0x03 {
						target.incoming = true
					}
				}
				if live && emit != nil && emit.mode.ownedExceptionReferences {
					for i := range control.clauses {
						control.clauses[i].hiddenRefs = append([]bool(nil), stackRefs[:h]...)
						control.clauses[i].collectorPC = emit.sourcePC
					}
				}
				exceptionControls[depth] = control
				if live && emit != nil {
					emit.beginExceptionHandler(control, depth)
				}
			}
			if op == 0x03 && live && emit != nil {
				emit.emitProductionInterruptPoll()
			}
			if op == 0x04 && live && emit != nil {
				fr.falseSite = emit.BranchZero(5)
			}
			ctrl[depth] = fr
			depth++
			for i, wide := range params {
				if err = push(wide); err != nil {
					return integerSummary{}, err
				}
				stackRefs[h-1] = len(paramRefs) != 0 && paramRefs[i]
			}
		case 0x05:
			fr := &ctrl[depth-1]
			if fr.kind != 0x04 || fr.hasElse {
				return integerSummary{}, fmt.Errorf("rv64: invalid validated else")
			}
			if err = match(fr.results, fr.resultRefs, true, true); err != nil {
				return integerSummary{}, err
			}
			fr.then = live
			fr.hasElse = true
			fr.unreachable = false
			if live && emit != nil {
				fr.sites = append(fr.sites, emit.Jump())
			}
			if fr.entry && emit != nil {
				if err = patch(fr.falseSite, position()); err != nil {
					return integerSummary{}, err
				}
			}
			live = fr.entry
			h = fr.base
			for i, wide := range fr.params {
				if err = push(wide); err != nil {
					return integerSummary{}, err
				}
				stackRefs[h-1] = len(fr.paramRefs) != 0 && fr.paramRefs[i]
			}
		case 0x0b:
			fr := ctrl[depth-1]
			if fr.kind == 0x04 && !fr.hasElse && !integerSameClasses(fr.params, fr.paramRefs, fr.results, fr.resultRefs) {
				return integerSummary{}, unsupported("integer result if requires else")
			}
			if err = match(fr.results, fr.resultRefs, true, true); err != nil {
				return integerSummary{}, err
			}
			if fr.kind == 0x1f {
				control := exceptionControls[depth-1]
				if emit != nil && control.active {
					skip := -1
					if live || fr.incoming {
						emit.restoreExceptionHandlers(depth - 1)
						skip = emit.Jump()
					}
					emit.exception.active = emit.exception.active[:len(emit.exception.active)-1]
					if err := emit.emitExceptionHandler(control, func(clause *exceptionCatch) error {
						target := &ctrl[clause.target]
						emit.copyExceptionPayload(clause, target.base, 1)
						emit.restoreExceptionHandlers(clause.target)
						site := emit.Jump()
						if target.kind == 0x03 {
							return patch(site, target.start)
						}
						target.sites = append(target.sites, site)
						return nil
					}); err != nil {
						return integerSummary{}, err
					}
					if skip >= 0 {
						if err := patch(skip, position()); err != nil {
							return integerSummary{}, err
						}
					}
				} else if emit != nil {
					emit.emitInactiveExceptionCopies(control)
				}
				delete(exceptionControls, depth-1)
			}
			if emit != nil {
				for _, site := range fr.sites {
					if err = patch(site, position()); err != nil {
						return integerSummary{}, err
					}
				}
				if fr.kind == 0x04 && !fr.hasElse && fr.entry {
					if err = patch(fr.falseSite, position()); err != nil {
						return integerSummary{}, err
					}
				}
			}
			live = live || fr.incoming || fr.then || fr.kind == 0x04 && !fr.hasElse && fr.entry
			h = fr.base
			for index, wide := range fr.results {
				if err = push(wide); err != nil {
					return integerSummary{}, err
				}
				stackRefs[h-1] = len(fr.resultRefs) != 0 && fr.resultRefs[index]
			}
			depth--
			if depth == 0 && live && emit != nil {
				if len(fr.results) == 1 {
					emit.Load(5, emit.SpillOffset(0), fr.results[0])
					emit.Return(5, fr.results[0], 0)
				} else {
					emit.a.Ld(enc.Scratch0, enc.SP, 8)
					for j, wide := range fr.results {
						emit.Load(5, emit.SpillOffset(j), wide)
						emit.a.Sd(enc.X5, enc.Scratch0, int32(j*8))
					}
					emit.Constant(10, 0, true)
				}
			}
		case 0x08, 0x0a:
			if !exceptionMode {
				return integerSummary{}, unsupported("throw without EH source proof")
			}
			if op == 0x08 {
				tag, err := r.U32()
				if err != nil {
					return integerSummary{}, err
				}
				sig, err := exceptionTagSignature(state.exceptionModule, tag)
				if err != nil {
					return integerSummary{}, err
				}
				var values, references [shared.MaxEHTagPayloadWords]bool
				for i, typ := range sig.Params {
					references[i] = typ.Kind() == wasm.ValRef
					values[i] = scalarWide(typ) || references[i]
				}
				if err := match(values[:len(sig.Params)], references[:len(sig.Params)], false, true); err != nil {
					return integerSummary{}, err
				}
				h -= len(sig.Params)
				if live && emit != nil {
					emit.throwException(tag, sig.Params, h, 1)
				}
			} else {
				if _, err := popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.throwExceptionReference(h)
				}
			}
			live = false
			ctrl[depth-1].unreachable = true
			h = ctrl[depth-1].base
		case 0x0c, 0x0d:
			label, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if op == 0x0d {
				if e = condition(); e != nil {
					return integerSummary{}, e
				}
				skip := -1
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), false)
					skip = emit.BranchZero(5)
				}
				if e = branch(label, true); e != nil {
					return integerSummary{}, e
				}
				if live && emit != nil {
					if e = patch(skip, position()); e != nil {
						return integerSummary{}, e
					}
				}
			} else {
				if e = branch(label, false); e != nil {
					return integerSummary{}, e
				}
				live = false
				ctrl[depth-1].unreachable = true
				h = ctrl[depth-1].base
			}
		case 0xd5, 0xd6:
			label, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if !privateRefs || !state.referenceCalls || uint64(label) >= uint64(depth) {
				return integerSummary{}, unsupported("reference branch profile/label")
			}
			fr := &ctrl[depth-1-int(label)]
			values, references := fr.results, fr.resultRefs
			if fr.kind == 0x03 {
				values, references = fr.params, fr.paramRefs
			}
			nonNull := op == 0xd6
			prefix := len(values)
			if nonNull {
				if prefix == 0 || len(references) == 0 || !references[prefix-1] {
					return integerSummary{}, unsupported("br_on_non_null requires a reference label result")
				}
				prefix--
			}
			floor := ctrl[depth-1].base
			if h <= floor && !ctrl[depth-1].unreachable {
				return integerSummary{}, unsupported("reference branch operand underflow")
			}
			if h > floor && !stackUnknown[h-1] && !stackRefs[h-1] {
				return integerSummary{}, unsupported("reference branch operand class")
			}
			if _, err = popClass(true); err != nil {
				return integerSummary{}, err
			}
			// Validate label payloads against this control frame's typing floor,
			// including concrete operands in dead code. Missing dead operands are
			// virtual; they never cause loads or copies in the emitted function.
			missing := max(0, prefix-(h-floor))
			if missing != 0 && !ctrl[depth-1].unreachable || h+missing >= len(stack) {
				return integerSummary{}, unsupported("reference branch payload bound/underflow")
			}
			for j := 0; j < prefix; j++ {
				at := h - prefix + j
				ref := len(references) != 0 && references[j]
				if at >= floor && !stackUnknown[at] && (stack[at] != values[j] || stackRefs[at] != ref) {
					return integerSummary{}, unsupported("reference branch payload class")
				}
			}
			if missing != 0 {
				copy(stack[floor+missing:h+missing], stack[floor:h])
				copy(stackRefs[floor+missing:h+missing], stackRefs[floor:h])
				copy(stackUnknown[floor+missing:h+missing], stackUnknown[floor:h])
				h += missing
			}
			// Label payloads are popped and restored with their declared types;
			// this also specializes present unknown and missing virtual values.
			for j := 0; j < prefix; j++ {
				at := h - prefix + j
				stack[at] = values[j]
				stackRefs[at] = len(references) != 0 && references[j]
				stackUnknown[at] = false
			}
			skip := -1
			if live && emit != nil {
				emit.Load(5, emit.SpillOffset(h), true)
				condition := enc.NE // non-null fallthrough skips the taken null edge
				if nonNull {
					condition = enc.EQ
				}
				skip = emit.a.BranchLong(condition, enc.X5, enc.Zero)
			}
			if nonNull {
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			}
			if err = branch(label, true); err != nil {
				return integerSummary{}, err
			}
			if live && emit != nil {
				if err = patch(skip, position()); err != nil {
					return integerSummary{}, err
				}
			}
			if nonNull {
				h-- // null fallthrough consumes the reference, retaining the prefix
			} else if err = pushReference(); err != nil {
				return integerSummary{}, err
			}
		case 0x0e:
			n, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if n > maxTableEntries {
				// Large tables use one byte or halfword per target, rather than duplicating
				// a comparison and payload transfer for every repeated label.
				// The module byte limit bounds data; control depth and the usual
				// transfer budget independently bound executable dispatch code.
				if n >= MaxModuleBytes || uint64(n)+1 > uint64(r.BytesLeft()) {
					return integerSummary{}, unsupported("branch table bound")
				}
				if e = condition(); e != nil {
					return integerSummary{}, e
				}
				var targetStorage [1 + maxControlNesting]bool
				targets := targetStorage[:]
				if depth > len(targets) {
					targets = make([]bool, depth)
				}
				signatureArity := -1
				dataSkip := -1
				wideLabels := depth > 256
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), false)
					dataSkip, e = emit.beginBranchTable(n, wideLabels)
					if e != nil {
						return integerSummary{}, e
					}
				}
				for i := uint32(0); i <= n; i++ {
					label, e := r.U32()
					if e != nil {
						return integerSummary{}, e
					}
					if uint64(label) >= uint64(depth) {
						return integerSummary{}, unsupported("integer branch table label")
					}
					if !targets[label] {
						fr := &ctrl[depth-1-int(label)]
						values, references := fr.results, fr.resultRefs
						if fr.kind == 0x03 {
							values, references = fr.params, fr.paramRefs
						}
						if signatureArity < 0 {
							signatureArity = len(values)
						} else if signatureArity != len(values) {
							return integerSummary{}, unsupported("integer branch table arity")
						}
						if e = match(values, references, false, false); e != nil {
							return integerSummary{}, e
						}
						targets[label] = true
					}
					if live && emit != nil {
						emit.a.B = append(emit.a.B, byte(label))
						if wideLabels {
							emit.a.B = append(emit.a.B, byte(label>>8))
						}
					}
				}
				if live && emit != nil {
					for emit.Position()&3 != 0 {
						emit.a.B = append(emit.a.B, 0)
					}
					if e = patch(dataSkip, position()); e != nil {
						return integerSummary{}, e
					}
				}
				for label, seen := range targets {
					if !seen {
						continue
					}
					skip := -1
					if live && emit != nil {
						emit.Constant(6, int64(label), false)
						skip = emit.a.BranchLong(enc.NE, enc.X5, enc.X6)
					}
					if e = branch(uint32(label), false); e != nil {
						return integerSummary{}, e
					}
					if live && emit != nil {
						if e = patch(skip, position()); e != nil {
							return integerSummary{}, e
						}
					}
				}
				live = false
				ctrl[depth-1].unreachable = true
				h = ctrl[depth-1].base
				break
			}
			if int(n) > workLimit-budget {
				return integerSummary{}, unsupported("branch table bound")
			}
			budget += int(n)
			if e = condition(); e != nil {
				return integerSummary{}, e
			}
			if live && emit != nil {
				emit.Load(5, emit.SpillOffset(h), false)
			}
			signatureArity := -1
			for i := uint32(0); i <= n; i++ {
				label, e := r.U32()
				if e != nil {
					return integerSummary{}, e
				}
				if uint64(label) >= uint64(depth) {
					return integerSummary{}, unsupported("integer branch table label")
				}
				fr := &ctrl[depth-1-int(label)]
				values := fr.results
				if fr.kind == 0x03 {
					values = fr.params
				}
				if signatureArity < 0 {
					signatureArity = len(values)
				} else if signatureArity != len(values) {
					return integerSummary{}, unsupported("integer branch table arity")
				}
				// Each target checks the original payload independently. Unknown
				// dead values can match heterogeneous equal-arity label types.
				skip := -1
				if i < n && live && emit != nil {
					emit.Constant(6, int64(i), false)
					skip = emit.a.BranchLong(enc.NE, enc.X5, enc.X6)
				}
				if e = branch(label, false); e != nil {
					return integerSummary{}, e
				}
				if i < n && live && emit != nil {
					if e = patch(skip, position()); e != nil {
						return integerSummary{}, e
					}
				}
			}
			live = false
			ctrl[depth-1].unreachable = true
			h = ctrl[depth-1].base
		case 0x0f:
			if err = branch(uint32(depth-1), false); err != nil {
				return integerSummary{}, err
			}
			live = false
			ctrl[depth-1].unreachable = true
			h = ctrl[depth-1].base
		case 0x1a:
			if _, _, err = popAny(); err != nil {
				return integerSummary{}, err
			}
			if useExpressions && live {
				emit.expressions.Take(h)
			}
		case 0x1b, 0x1c:
			var typedWide, typedRef bool
			if op == 0x1c {
				n, e := r.U32()
				if e != nil {
					return integerSummary{}, e
				}
				bt, e := internalSelectType(&r, privateRefs && state.referenceCalls, referenceTypes)
				if e != nil {
					return integerSummary{}, e
				}
				if n != 1 || bt != 0x7f && bt != 0x7e && (!floating || bt != 0x7d && bt != 0x7c) && !(privateRefs && bt == 0x70) {
					return integerSummary{}, unsupported("noninteger typed select")
				}
				typedRef = bt == 0x70
				typedWide = bt == 0x7e || bt == 0x7c || typedRef
			}
			// Missing operands are polymorphic only at this frame's explicit
			// unreachable floor. Concrete dead operands retain their classes.
			floor := ctrl[depth-1].base
			missing := max(0, 3-(h-floor))
			if missing != 0 && !ctrl[depth-1].unreachable {
				return integerSummary{}, unsupported("select operand underflow")
			}
			if h+missing > len(stack) {
				return integerSummary{}, unsupported("select operand bound")
			}
			if missing != 0 {
				copy(stack[floor+missing:h+missing], stack[floor:h])
				copy(stackRefs[floor+missing:h+missing], stackRefs[floor:h])
				copy(stackUnknown[floor+missing:h+missing], stackUnknown[floor:h])
				for i := 0; i < missing; i++ {
					stack[floor+i], stackRefs[floor+i] = false, false
					stackUnknown[floor+i] = true
				}
				h += missing
			}
			cond := h - 1
			if !stackUnknown[cond] && (stack[cond] || stackRefs[cond]) {
				return integerSummary{}, unsupported("select condition class/width")
			}
			left, right := h-3, h-2
			w, unknown := typedWide, false
			if op == 0x1c {
				for _, at := range [2]int{left, right} {
					if !stackUnknown[at] && (stack[at] != typedWide || stackRefs[at] != typedRef) {
						return integerSummary{}, unsupported("typed select operand class/width")
					}
				}
			} else {
				if !stackUnknown[left] && stackRefs[left] || !stackUnknown[right] && stackRefs[right] {
					return integerSummary{}, unsupported("untyped select reference operand")
				}
				if !stackUnknown[left] && !stackUnknown[right] && stack[left] != stack[right] {
					return integerSummary{}, unsupported("untyped select operand width")
				}
				unknown = stackUnknown[left] && stackUnknown[right]
				w = stack[left]
				if stackUnknown[left] {
					w = stack[right]
				}
			}
			h -= 3
			if live && emit != nil {
				emit.Load(5, emit.SpillOffset(cond), false)
				emit.Load(6, emit.SpillOffset(h+1), w)
				emit.Load(7, emit.SpillOffset(h), w)
				site := emit.BranchZero(5)
				emit.Move(5, 7, w)
				end := emit.Jump()
				if err = patch(site, position()); err != nil {
					return integerSummary{}, err
				}
				emit.Move(5, 6, w)
				if err = patch(end, position()); err != nil {
					return integerSummary{}, err
				}
				emit.Store(emit.SpillOffset(h), 5, w)
			}
			if err = push(w); err != nil {
				return integerSummary{}, err
			}
			stackRefs[h-1] = typedRef
			stackUnknown[h-1] = unknown
		case 0x20, 0x21, 0x22:
			idx, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if int(idx) >= nlocals {
				return integerSummary{}, fmt.Errorf("rv64: invalid validated local")
			}
			w := locals[idx]
			if op == 0x20 {
				if live && emit != nil {
					if useExpressions && !localRefs[idx] {
						emit.pushExpression(h, shared.ExpressionFrame, w, int64(emit.LocalOffset(int(idx))))
					} else {
						emit.Load(5, emit.LocalOffset(int(idx)), w)
						emit.Store(emit.SpillOffset(h), 5, w)
					}
				}
				if err = push(w); err != nil {
					return integerSummary{}, err
				}
				stackRefs[h-1] = localRefs[idx]
			} else {
				if _, err = popClass(localRefs[idx]); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), w)
					emit.Store(emit.LocalOffset(int(idx)), 5, w)
				}
				if op == 0x22 {
					if err = push(w); err != nil {
						return integerSummary{}, err
					}
					stackRefs[h-1] = localRefs[idx]
				}
			}
		case 0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0x25, 0x26:
			if !privateRefs {
				return integerSummary{}, unsupported("reference instruction without retained reference state")
			}
			switch op {
			case 0xd0:
				heap, e := r.S33()
				if e != nil {
					return integerSummary{}, e
				}
				genericRootedNull := state.gcRootedScalar && (heap >= 0 && (referenceTypes.rootedStruct(uint32(heap)) || referenceTypes.rootedArray(uint32(heap)) || referenceTypes.function(uint32(heap))) || rootedAbstractObjectHeapS33(heap) || heap == -20 || heap == -16 || heap == -13 || heap == -17 || heap == -14)
				exceptionNull := exceptionMode && (heap == -23 || heap == -12 || heap == -16 || heap == -13 || heap == -17 || heap == -14 || heap >= 0 && referenceTypes.function(uint32(heap)))
				if state.gcRootedScalar && !genericRootedNull && !exceptionNull {
					return integerSummary{}, unsupported("generic rooted scalar ref.null heap")
				}
				abstractNull := state.gcRefTestAbstract && (heap == -13 || heap == -14 || heap == -15 || heap == -16 || heap == -17 || heap == -18 || heap == -21 || heap == -22)
				publicNull := referenceTypes.publicReferences && (rootedAbstractObjectHeapS33(heap) || heap == -20 || heap == -17 || heap == -13 || heap == -14 || heap >= 0 && referenceTypes.function(uint32(heap)))
				if heap != -16 && !publicNull && !exceptionNull && !genericRootedNull && !abstractNull && !(state.i31Core && heap == -20) && !(state.i31RefTest && heap == -18) && !(state.i31RefEq && heap == -19) && !(state.core3RefIsNullExecution && heap == -17) && !(state.gcRefTestConcrete && (heap == -21 || heap >= 0 && heap < 8)) && !(state.gcTypeSubtypingRuntimeCallCast && heap >= 0 && heap < 3) && !(state.gcTypeSubtypingLink == rv64GCTypeSubtypingLinkProviderVariant && heap >= 0 && heap < 3) && !(state.gcArrayInitElem && heap == 2) && !(state.gcArrayInitData && heap == 1) && !(state.gcArrayFill && heap == 1) && !(state.gcArrayCopy && (heap == 0 || heap == 1)) && (!(state.dynamicTailCalls && !functionRefs || state.referenceCalls) || heap < 0 || !referenceTypes.function(uint32(heap))) {
					return integerSummary{}, unsupported("private abstract funcref null only")
				}
				if live && emit != nil {
					emit.Constant(5, 0, true)
					emit.Store(emit.SpillOffset(h), 5, true)
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case 0xd1:
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), true)
					emit.a.Sltiu(enc.X5, enc.X5, 1)
					emit.Store(emit.SpillOffset(h), 5, false)
				}
				if err = push(false); err != nil {
					return integerSummary{}, err
				}
			case 0xd4:
				if !state.referenceCalls && !state.gcRefTestAbstract && !state.gcRootedScalar {
					return integerSummary{}, unsupported("ref.as_non_null requires private typed-reference profile")
				}
				// An unknown value at an unreachable floor is polymorphic. An
				// explicitly pushed numeric value still cannot become a reference.
				if h <= ctrl[depth-1].base && !ctrl[depth-1].unreachable {
					return integerSummary{}, unsupported("ref.as_non_null operand underflow")
				}
				if h > ctrl[depth-1].base && !stackUnknown[h-1] && !stackRefs[h-1] {
					return integerSummary{}, unsupported("ref.as_non_null operand class")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.referenceAsNonNull(emit.SpillOffset(h))
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case 0xd2:
				idx, e := r.U32()
				if e != nil {
					return integerSummary{}, e
				}
				if !descriptorRefs || uint64(idx) < uint64(state.importedFunctions) && !state.importReferences || uint64(idx) >= uint64(len(state.functions)) {
					return integerSummary{}, unsupported("private ref.func index")
				}
				if live && emit != nil {
					emit.functionReference(idx)
					emit.Store(emit.SpillOffset(h), 5, true)
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case 0xd3:
				if !state.i31RefEq && !state.gcRootedScalar {
					return integerSummary{}, unsupported("ref.eq outside exact compact i31 profile")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(6, emit.SpillOffset(h), true)
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), true)
					emit.a.Xor(enc.X5, enc.X5, enc.X6)
					emit.a.Sltiu(enc.X5, enc.X5, 1)
					emit.Store(emit.SpillOffset(h), 5, false)
				}
				if err = push(false); err != nil {
					return integerSummary{}, err
				}
			case 0x25, 0x26:
				idx, e := r.U32()
				if e != nil {
					return integerSummary{}, e
				}
				tableWide, tableOK := state.tableWidth(idx)
				if !tableOK {
					return integerSummary{}, unsupported("private table index")
				}
				compactReference, compactOK := state.tableCompactReference(idx)
				if !compactOK {
					return integerSummary{}, unsupported("private table reference layout")
				}
				if op == 0x26 {
					if functionRefs {
						err = match(inlineResults[1][:], inlineReference[:], false, true)
						if err == nil {
							h--
						}
					} else {
						_, err = popClass(true)
					}
					if err != nil {
						return integerSummary{}, err
					}
					if live && emit != nil {
						emit.Load(28, emit.SpillOffset(h), true)
					}
				}
				if functionRefs {
					if tableWide {
						err = popWidth(true)
					} else {
						err = condition() // Exact i32 at this frame's current floor.
					}
				} else {
					err = popWidth(tableWide)
				}
				if err != nil {
					return integerSummary{}, err
				}
				gcTableSet := op == 0x26 && (state.gcRootedScalar && compactReference || state.gcRefTestTable || state.gcRefTestConcrete || state.gcRefTestAbstract && idx != 1)
				if gcTableSet {
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("GC table store helper count")
					}
				}
				if live && emit != nil {
					if gcTableSet {
						emit.gcObjectTableSet(h, idx, emit.externPersistentRoots(wasm.InstrTableSet, idx, 0, stackRefs[:h+2])...)
					} else {
						emit.Load(5, emit.SpillOffset(h), tableWide)
						emit.privateTableEntry(idx, compactReference)
					}
					if op == 0x25 {
						if compactReference {
							emit.a.Ld(enc.X5, enc.X6, 0)
						} else {
							emit.a.Ld(enc.X5, enc.X6, 24)
						}
						emit.Store(emit.SpillOffset(h), 5, true)
					} else if !gcTableSet {
						if compactReference {
							emit.a.Sd(enc.X28, enc.X6, 0)
						} else {
							emit.storePrivateReference()
						}
					}
				}
				if op == 0x25 {
					if err = pushReference(); err != nil {
						return integerSummary{}, err
					}
				}
			}
		case 0x10:
			idx, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || uint64(idx) >= uint64(len(state.functions)) {
				return integerSummary{}, unsupported("nonlocal direct call")
			}
			sig := state.functions[idx]
			callCount++
			if callCount > maxFunctionCallSites {
				return integerSummary{}, unsupported("direct call count/slot budget")
			}
			var paramRefs, resultRefs []bool
			if functionRefs || i31Refs {
				sig.params, sig.results, paramRefs, resultRefs, err = integerControlSignature(sig, referenceTypes, true, state.referenceCalls, floating, &budget, workLimit)
				if err != nil {
					return integerSummary{}, err
				}
				if err = match(sig.params, paramRefs, false, true); err != nil {
					return integerSummary{}, err
				}
				h -= len(sig.params)
			} else {
				if err = integerCallable(sig, floating); err != nil {
					return integerSummary{}, err
				}
				budget += len(sig.params) + len(sig.results)
				if budget > workLimit {
					return integerSummary{}, unsupported("direct call count/slot budget")
				}
				for range sig.params {
					if _, err = pop(); err != nil {
						return integerSummary{}, err
					}
				}
			}
			if live && emit != nil {
				emit.directCall(idx, sig, h, state.importedFunctions, stackRefs[:h])
			}
			for i, wide := range sig.results {
				if err = push(wide); err != nil {
					return integerSummary{}, err
				}
				stackRefs[h-1] = len(resultRefs) != 0 && resultRefs[i]
			}
		case 0x12:
			idx, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || !state.localTailCalls || !state.production || uint64(idx) >= uint64(len(state.functions)) || idx < uint32(state.importedFunctions) && !state.importTailCalls {
				return integerSummary{}, unsupported("defined local tail target required")
			}
			sig := state.functions[idx]
			importedTail := idx < uint32(state.importedFunctions)
			if importedTail {
				importTails++
			}
			callCount++
			if callCount > maxFunctionCallSites {
				return integerSummary{}, unsupported("local tail count/slot budget")
			}
			if functionRefs || i31Refs {
				// The private directory already admits both signatures. Carrier
				// classes alone cannot establish exact heap/nullability results.
				if err = admitReferenceTailResults(ft, sig.signature, state.publicReferences || state.gcRootedScalar); err != nil {
					return integerSummary{}, err
				}
				var paramRefs []bool
				sig.params, sig.results, paramRefs, _, err = integerControlSignature(sig, referenceTypes, true, state.referenceCalls, floating, &budget, workLimit)
				if err != nil {
					return integerSummary{}, err
				}
				if err = match(sig.params, paramRefs, false, true); err != nil {
					return integerSummary{}, err
				}
				h -= len(sig.params)
			} else {
				if err = integerCallable(sig, floating); err != nil {
					return integerSummary{}, err
				}
				if err = admitLocalTailSignature(ft, sig.signature); err != nil {
					return integerSummary{}, err
				}
				budget += len(sig.params) + len(sig.results)
				if budget > workLimit {
					return integerSummary{}, unsupported("local tail count/slot budget")
				}
				for j := len(sig.params) - 1; j >= 0; j-- {
					if err = popWidth(sig.params[j]); err != nil {
						return integerSummary{}, err
					}
				}
			}
			if live && emit != nil {
				emit.restoreExceptionHandlers(0)
				if importedTail {
					emit.importTailCall(idx, sig.signature, h, emit.SpillOffset, 8)
				} else {
					emit.localTailCall(idx, sig, h, state.importedFunctions)
				}
			}
			live = false
			ctrl[depth-1].unreachable = true
			h = ctrl[depth-1].base
		case 0x14:
			typeIndex, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || !state.production || !state.referenceCalls || !state.foreignTableCalls || !privateRefs || uint64(typeIndex) >= uint64(len(state.types)) {
				return integerSummary{}, unsupported("call_ref retained owner/signature contract")
			}
			sig := state.types[typeIndex]
			callParams := sig.params
			callResults := sig.results
			callParamRefs := []bool(nil)
			callResultRefs := []bool(nil)
			referenceCarriers := false
			if err = integerCallable(sig, floating); err != nil {
				rootedReferenceCall := state.gcRootedScalar && sig.signature != nil
				if !rootedReferenceCall && !state.publicReferences && (!state.publicReferenceCarrierType(typeIndex) || sig.signature == nil || !publicReferenceCarrierTarget(sig.signature)) {
					return integerSummary{}, err
				}
				callParams, callResults, callParamRefs, callResultRefs, err = integerControlSignature(sig, referenceTypes, true, true, floating, &budget, workLimit)
				if err != nil {
					return integerSummary{}, err
				}
				referenceCarriers = true
			}
			callCount++
			if !referenceCarriers {
				budget += len(sig.params) + len(sig.results)
			}
			budget++ // callable reference
			tableBridgeBytes += nativeTableCallCodeBound(len(sig.params), len(sig.results))
			if callCount > maxFunctionCallSites || budget > workLimit {
				return integerSummary{}, unsupported("call_ref count/slot budget")
			}
			if functionRefs || i31Refs {
				if err = match(inlineResults[1][:], inlineReference[:], false, true); err != nil {
					return integerSummary{}, err
				}
				h--
			} else if _, err = popClass(true); err != nil {
				return integerSummary{}, err
			}
			referenceSlot := h
			if functionRefs || i31Refs {
				if err = match(callParams, callParamRefs, false, true); err != nil {
					return integerSummary{}, err
				}
				h -= len(callParams)
			} else {
				for j := len(sig.params) - 1; j >= 0; j-- {
					if err = popWidth(sig.params[j]); err != nil {
						return integerSummary{}, err
					}
				}
			}
			if live && emit != nil {
				emit.referenceCall(sig.signature, sig.key, h, referenceSlot, emit.SpillOffset, 8, stackRefs[:h], typeIndex)
			}
			for i, wide := range callResults {
				if len(callResultRefs) != 0 && callResultRefs[i] {
					err = pushReference()
				} else {
					err = push(wide)
				}
				if err != nil {
					return integerSummary{}, err
				}
			}

		case 0x15:
			typeIndex, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || !state.production || !state.dynamicTailCalls || !state.localTailCalls || !state.importTailCalls || !state.foreignTableCalls || functionRefs && !state.referenceCalls || !privateRefs || uint64(typeIndex) >= uint64(len(state.types)) {
				return integerSummary{}, unsupported("private dynamic typed tail profile required")
			}
			sig := state.types[typeIndex]
			callParams := sig.params
			callParamRefs := []bool(nil)
			referenceCarriers := false
			if err = integerCallable(sig, floating); err != nil {
				publicCarrier := state.gcRootedScalar || state.publicReferences && primitiveReferenceTargetWithTypes(sig.signature, referenceTypes, false)
				if !publicCarrier && (!state.publicReferenceCarrierType(typeIndex) || sig.signature == nil || !publicReferenceCarrierTarget(sig.signature)) {
					return integerSummary{}, err
				}
				callParams, _, callParamRefs, _, err = integerControlSignature(sig, referenceTypes, true, true, floating, &budget, workLimit)
				if err != nil {
					return integerSummary{}, err
				}
				referenceCarriers = true
			}
			if functionRefs || i31Refs {
				err = admitReferenceTailResults(ft, sig.signature, state.publicReferences || state.gcRootedScalar)
			} else {
				err = admitLocalTailSignature(ft, sig.signature)
			}
			if err != nil {
				return integerSummary{}, err
			}
			importTails++
			callCount++
			if !referenceCarriers {
				budget += len(sig.params) + len(sig.results)
			}
			budget++
			if callCount > maxFunctionCallSites || budget > workLimit {
				return integerSummary{}, unsupported("typed reference tail count/slot budget")
			}
			if functionRefs || i31Refs {
				if err = match(inlineResults[1][:], inlineReference[:], false, true); err != nil {
					return integerSummary{}, err
				}
				h--
			} else if _, err = popClass(true); err != nil {
				return integerSummary{}, err
			}
			referenceSlot := h
			if functionRefs || i31Refs {
				if err = match(callParams, callParamRefs, false, true); err != nil {
					return integerSummary{}, err
				}
				h -= len(callParams)
			} else {
				for j := len(sig.params) - 1; j >= 0; j-- {
					if err = popWidth(sig.params[j]); err != nil {
						return integerSummary{}, err
					}
				}
			}
			if live && emit != nil {
				emit.restoreExceptionHandlers(0)
				emit.dynamicReferenceTailCall(typeIndex, sig.signature, h, referenceSlot, emit.SpillOffset, 8)
			}
			live = false
			ctrl[depth-1].unreachable = true
			h = ctrl[depth-1].base
		case 0x11, 0x13:
			typeIndex, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			tableIndex, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || !state.production || !state.ownedTable || uint64(typeIndex) >= uint64(len(state.types)) {
				return integerSummary{}, unsupported("private table call_indirect shape")
			}
			tableWide, tableOK := state.tableWidth(tableIndex)
			if !tableOK {
				return integerSummary{}, unsupported("private table call_indirect index")
			}
			sig := state.types[typeIndex]
			var paramRefs, resultRefs []bool
			subtypeCall := state.gcRootedScalar || state.gcTypeSubtypingRuntimeCallCast && typeIndex < 3 || state.publicReferences && primitiveReferenceTargetWithTypes(sig.signature, referenceTypes, false)
			if subtypeCall {
				sig.params, sig.results, paramRefs, resultRefs, err = integerControlSignature(sig, referenceTypes, true, true, floating, &budget, workLimit)
			} else {
				err = integerCallable(sig, floating)
			}
			if err != nil {
				return integerSummary{}, err
			}
			tail := op == 0x13
			if tail {
				if !state.dynamicTailCalls && (tableIndex != 0 || tableWide) {
					return integerSummary{}, unsupported("indexed indirect tail call")
				}
				// The local profile excludes imported/foreign targets; the dynamic
				// profile authenticates those through retained native factories.
				if !state.localTailCalls || state.dynamicTailCalls && (!state.importTailCalls || !state.foreignTableCalls) || !state.dynamicTailCalls && (state.foreignTableCalls || state.importedFunctions != 0) {
					return integerSummary{}, unsupported("owned defined indirect tail profile required")
				}
				if functionRefs || i31Refs {
					err = admitReferenceTailResults(ft, sig.signature, state.publicReferences || state.gcRootedScalar)
				} else {
					err = admitLocalTailSignature(ft, sig.signature)
				}
				if err != nil {
					return integerSummary{}, err
				}
				if state.dynamicTailCalls {
					importTails++
				}
			} else {
				tableBridgeBytes += nativeTableCallCodeBound(len(sig.params), len(sig.results))
			}
			callCount++
			if !subtypeCall {
				budget += len(sig.params) + len(sig.results)
			}
			if callCount > maxFunctionCallSites || budget > workLimit {
				return integerSummary{}, unsupported("indirect call count/slot budget")
			}
			if functionRefs || i31Refs {
				if tableWide {
					err = popWidth(true)
				} else {
					err = condition()
				}
			} else if tail {
				err = popWidth(tableWide)
			} else if tableWide {
				err = popWidth(true)
			} else {
				_, err = pop()
			}
			if err != nil {
				return integerSummary{}, err
			}
			indexSlot := h
			if functionRefs || i31Refs {
				if err = match(sig.params, paramRefs, false, true); err != nil {
					return integerSummary{}, err
				}
				h -= len(sig.params)
			} else {
				for j := len(sig.params) - 1; j >= 0; j-- {
					if tail {
						err = popWidth(sig.params[j])
					} else {
						_, err = pop()
					}
					if err != nil {
						return integerSummary{}, err
					}
				}
			}
			if live && emit != nil {
				if tail {
					emit.restoreExceptionHandlers(0)
					if state.dynamicTailCalls {
						emit.dynamicIndirectTailCall(typeIndex, sig.signature, sig.key, h, indexSlot, tableWide, tableIndex, emit.SpillOffset, 8)
					} else {
						emit.localIndirectTailCall(sig.signature, sig.key, h, indexSlot, emit.SpillOffset)
					}
				} else {
					if subtypeCall {
						keys := []uint64{sig.key}
						if state.sourceFunctions != nil {
							var ok bool
							keys, ok = state.sourceFunctions.subtypeKeys(typeIndex)
							if !ok {
								return integerSummary{}, unsupported("indirect function subtype key bound")
							}
						}
						emit.indirectCallKeys(sig, keys, h, indexSlot, tableWide, tableIndex, stackRefs[:h], typeIndex)
					} else {
						emit.indirectCall(sig, h, indexSlot, tableWide, tableIndex, stackRefs[:h])
					}
				}
			}
			if tail {
				live = false
				ctrl[depth-1].unreachable = true
				h = ctrl[depth-1].base
				continue
			}
			for i, wide := range sig.results {
				if err = push(wide); err != nil {
					return integerSummary{}, err
				}
				stackRefs[h-1] = len(resultRefs) != 0 && resultRefs[i]
			}
		case 0x23, 0x24:
			idx, e := r.U32()
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || int(idx) >= len(state.globals) {
				return integerSummary{}, unsupported("global index")
			}
			g := state.globals[idx]
			reference := g.reference || wasm.EqualValType(g.typ, wasm.FuncRef) || state.i31Core && (isI31CoreRef(g.typ) || wasm.EqualValType(g.typ, wasm.I31Ref) || wasm.EqualValType(g.typ, wasm.AnyRef) || (state.gcStructPacked || state.gcStructBasic || state.gcArrayInitElem || state.gcArrayInitData || state.gcArrayFill || state.gcArrayCopy) && g.typ.Kind() == wasm.ValRef)
			if reference && !state.i31Core && (!privateRefs || !state.importReferences || g.mutable && !state.localMutableReferences) {
				return integerSummary{}, unsupported("immutable retained reference global required")
			}
			contextUsed = true
			if op == 0x24 {
				if !g.mutable {
					return integerSummary{}, unsupported("immutable global set")
				}
				if _, err = popClass(reference); err != nil {
					return integerSummary{}, err
				}
				functionCarrier := g.typ.Kind() == wasm.ValRef && (g.typ.Ref().Heap().Kind() == wasm.HeapTypeIndex || g.typ.Ref().Heap() == wasm.AbsHeap(wasm.HeapFunc) || g.typ.Ref().Heap() == wasm.AbsHeap(wasm.HeapNoFunc))
				parkedGlobalStore := state.publicReferenceStores && functionCarrier || state.mutableFuncrefGlobalClear || state.mutableFuncrefGlobalSetSelf || state.mutableFuncrefGlobalCopy || state.mutableFuncrefGlobalMove || state.mutableFuncrefGlobalBidirectionalCopy || state.mutableFuncrefGlobalLocalCopy || state.mutableFuncrefGlobalLocalPublish && idx == 0 || state.mutableFuncrefGlobalLocalTransfer || state.mutableFuncrefGlobalLocalExport || state.mutableFuncrefGlobalLocalObserve || state.mutableFuncrefGlobalLocalCall
				if state.gcRootedScalar && wasm.ExternReferenceType(g.typ) {
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("extern global helper count")
					}
					if live && emit != nil {
						emit.storeExternGlobal(emit.SpillOffset(h), idx, emit.externPersistentRoots(wasm.InstrGlobalSet, idx, 0, stackRefs[:h+1])...)
					}
				} else if parkedGlobalStore {
					want := uint32(0)
					if state.mutableFuncrefGlobalCopy || (state.mutableFuncrefGlobalMove && idx == 1) {
						want = 1
					}
					indexedStore := state.publicReferenceStores || state.mutableFuncrefGlobalBidirectionalCopy || state.mutableFuncrefGlobalLocalTransfer
					if (!indexedStore && idx != want) || state.mutableFuncrefGlobalLocalTransfer && idx != 1 && idx != 2 || !reference {
						return integerSummary{}, unsupported("mutable funcref store target")
					}
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("mutable funcref store helper count")
					}
					if live && emit != nil {
						if !state.publicReferenceStores && (state.mutableFuncrefGlobalClear || (state.mutableFuncrefGlobalMove && idx == 0)) {
							emit.clearGuestGlobal()
						} else if indexedStore {
							emit.storeGuestGlobalIndexed(h, idx)
						} else {
							emit.storeGuestGlobal(h)
						}
					}
				} else if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), g.wide)
					emit.global(idx, g.wide, true)
				}
			} else {
				if live && emit != nil {
					emit.global(idx, g.wide, false)
					emit.Store(emit.SpillOffset(h), 5, g.wide)
				}
				if reference {
					err = pushReference()
				} else {
					err = push(g.wide)
				}
				if err != nil {
					return integerSummary{}, err
				}
			}
		case 0xfc:
			var imm wasm.InstructionImmediate
			if err = profile.classifier.ClassifyInto(&r, op, &imm); err != nil {
				return integerSummary{}, err
			}
			wideOperands := 0
			switch imm.Kind {
			case wasm.InstrI64Add128, wasm.InstrI64Sub128:
				wideOperands = 4
			case wasm.InstrI64MulWideS, wasm.InstrI64MulWideU:
				wideOperands = 2
			}
			if wideOperands != 0 {
				for range wideOperands {
					if err = popWidth(true); err != nil {
						return integerSummary{}, err
					}
				}
				if live && emit != nil {
					if wideOperands == 4 {
						emit.wideAddSub(h, imm.Kind == wasm.InstrI64Sub128)
					} else {
						emit.wideMultiply(h, imm.Kind == wasm.InstrI64MulWideS)
					}
				}
				if err = push(true); err != nil {
					return integerSummary{}, err
				}
				if err = push(true); err != nil {
					return integerSummary{}, err
				}
				continue
			}
			if sub, ok := saturatingFloatKind(imm.Kind); ok && floating {
				if _, err = pop(); err != nil {
					return integerSummary{}, err
				}
				w, resultWide := sub&2 != 0, sub&4 != 0
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), w)
					emit.floatTrunc(w, resultWide, sub&1 != 0, true)
					emit.Store(emit.SpillOffset(h), 5, resultWide)
				}
				if err = push(resultWide); err != nil {
					return integerSummary{}, err
				}
				continue
			}
			if state == nil {
				return integerSummary{}, unsupported("bulk instruction without state")
			}
			if (state.gcArrayReference || state.gcArrayInitElem) && imm.Kind == wasm.InstrElemDrop && imm.Index == 0 && imm.Index2 == 0 {
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcElementDrop(imm.Index)
				}
				continue
			}
			if imm.Kind == wasm.InstrTableInit || imm.Kind == wasm.InstrElemDrop {
				if !privateRefs || imm.Kind == wasm.InstrTableInit && !state.ownedTable || uint64(imm.Index) >= uint64(state.elementCount) || imm.Kind == wasm.InstrElemDrop && imm.Index2 != 0 {
					return integerSummary{}, unsupported("private element index/shape")
				}
				if imm.Kind == wasm.InstrElemDrop {
					if state.gcRootedScalar && state.gcElementReference(imm.Index) {
						callCount++
						if callCount > maxFunctionCallSites {
							return integerSummary{}, unsupported("GC helper call count/slot budget")
						}
						if live && emit != nil {
							emit.gcObjectElementDrop(imm.Index)
						}
					} else if live && emit != nil {
						emit.privateElementDrop(imm.Index)
					}
				} else {
					tableWide, tableOK := state.tableWidth(imm.Index2)
					if !tableOK {
						return integerSummary{}, unsupported("private table.init index")
					}
					if functionRefs {
						operands := [3]bool{}
						operands[0] = tableWide
						if err = match(operands[:], nil, false, true); err != nil {
							return integerSummary{}, err
						}
					}
					for i, reg := range []uint8{5, 7, 6} {
						wide := i == 2 && tableWide
						if err = popWidth(wide); err != nil {
							return integerSummary{}, err
						}
						if live && emit != nil {
							emit.Load(reg, emit.SpillOffset(h), wide)
						}
					}
					compactReference, compactOK := state.tableCompactReference(imm.Index2)
					if !compactOK {
						return integerSummary{}, unsupported("private table.init reference layout")
					}
					if state.gcRootedScalar && compactReference {
						callCount++
						if callCount > maxFunctionCallSites {
							return integerSummary{}, unsupported("GC helper call count/slot budget")
						}
					}
					if live && emit != nil && state.gcRootedScalar && compactReference {
						emit.gcObjectTableInit(h, imm.Index, imm.Index2, emit.externPersistentRoots(imm.Kind, imm.Index, imm.Index2, stackRefs[:h+3])...)
					} else if live && emit != nil {
						emit.privateTableInitAt(imm.Index, imm.Index2, compactReference)
					}
				}
				continue
			}
			if imm.Kind == wasm.InstrTableFill || imm.Kind == wasm.InstrTableCopy || imm.Kind == wasm.InstrTableGrow {
				tableIndex, tableWide := uint32(0), state.table64
				sourceTableIndex := uint32(0)
				sourceTableWide := tableWide
				compactReference := false
				if imm.Kind == wasm.InstrTableGrow || imm.Kind == wasm.InstrTableFill || imm.Kind == wasm.InstrTableCopy {
					tableIndex = imm.Index
					var tableOK bool
					tableWide, tableOK = state.tableWidth(tableIndex)
					if !tableOK || imm.Kind == wasm.InstrTableGrow && !state.ownedTableGrowth {
						return integerSummary{}, unsupported("bounded private table mutation shape")
					}
					var compactOK bool
					compactReference, compactOK = state.tableCompactReference(tableIndex)
					if !compactOK {
						return integerSummary{}, unsupported("private table mutation reference layout")
					}
					if imm.Kind == wasm.InstrTableCopy {
						sourceTableIndex = imm.Index2
						sourceWide, sourceOK := state.tableWidth(sourceTableIndex)
						sourceTableWide = sourceWide
						sourceCompact, sourceCompactOK := state.tableCompactReference(sourceTableIndex)
						if !sourceOK || !sourceCompactOK || sourceCompact != compactReference {
							return integerSummary{}, unsupported("cross-table private copy width")
						}
					}
				}
				if !state.ownedTable || !privateRefs || imm.Kind != wasm.InstrTableCopy && imm.Index2 != 0 {
					return integerSummary{}, unsupported("bounded private table mutation shape")
				}
				if functionRefs {
					widths, references := [3]bool{}, [3]bool{}
					n := 3
					if imm.Kind == wasm.InstrTableGrow {
						n, widths[0], widths[1], references[0] = 2, true, tableWide, true
					} else if imm.Kind == wasm.InstrTableFill {
						widths[0], widths[1], widths[2], references[1] = tableWide, true, tableWide, true
					} else if imm.Kind == wasm.InstrTableCopy {
						widths = [3]bool{tableWide, sourceTableWide, tableWide && sourceTableWide}
					}
					if err = match(widths[:n], references[:n], false, true); err != nil {
						return integerSummary{}, err
					}
				}
				wideCount := tableWide && (imm.Kind != wasm.InstrTableCopy || sourceTableWide)
				if err = popWidth(wideCount); err != nil {
					return integerSummary{}, err
				}
				deltaSlot := h
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), wideCount)
				}
				wideSource := imm.Kind == wasm.InstrTableCopy && sourceTableWide
				if imm.Kind == wasm.InstrTableCopy {
					err = popWidth(wideSource)
				} else {
					_, err = popClass(true)
				}
				if err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(7, emit.SpillOffset(h), imm.Kind != wasm.InstrTableCopy || wideSource)
				}
				if imm.Kind != wasm.InstrTableGrow {
					wideDestination := tableWide && (imm.Kind == wasm.InstrTableFill || imm.Kind == wasm.InstrTableCopy)
					if err = popWidth(wideDestination); err != nil {
						return integerSummary{}, err
					}
					if live && emit != nil {
						emit.Load(6, emit.SpillOffset(h), wideDestination)
					}
				}
				if state.gcRootedScalar && compactReference {
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("GC helper call count/slot budget")
					}
				}
				if live && emit != nil {
					if state.gcRootedScalar && compactReference {
						switch imm.Kind {
						case wasm.InstrTableCopy:
							emit.gcObjectTableCopy(h, tableIndex, sourceTableIndex, emit.externPersistentRoots(imm.Kind, tableIndex, sourceTableIndex, stackRefs[:h+3])...)
						case wasm.InstrTableFill:
							emit.gcObjectTableFill(h, tableIndex, emit.externPersistentRoots(imm.Kind, tableIndex, 0, stackRefs[:h+3])...)
						case wasm.InstrTableGrow:
							emit.gcObjectTableGrow(h, tableIndex, emit.externPersistentRoots(imm.Kind, tableIndex, 0, stackRefs[:h+2])...)
						}
					} else {
						switch imm.Kind {
						case wasm.InstrTableCopy:
							emit.privateTableCopyBetween(tableIndex, sourceTableIndex, compactReference)
						case wasm.InstrTableFill:
							emit.privateTableFillAt(tableIndex, compactReference)
						case wasm.InstrTableGrow:
							emit.privateTableGrow(deltaSlot, tableWide, tableIndex, compactReference)
							emit.Store(emit.SpillOffset(h), 5, tableWide)
						}
					}
				}
				if imm.Kind == wasm.InstrTableGrow {
					if err = push(tableWide); err != nil {
						return integerSummary{}, err
					}
				}
				continue
			}
			if imm.Kind == wasm.InstrTableSize {
				wide, ok := state.tableWidth(imm.Index)
				if !privateRefs || !ok {
					return integerSummary{}, unsupported("private table.size index")
				}
				if live && emit != nil {
					emit.privateTableDescriptor(enc.X6, imm.Index)
					emit.a.Lwu(enc.X5, enc.X6, 0)
					emit.Store(emit.SpillOffset(h), 5, wide)
				}
				if err = push(wide); err != nil {
					return integerSummary{}, err
				}
				continue
			}
			switch imm.Kind {
			case wasm.InstrMemoryInit, wasm.InstrDataDrop:
				if int(imm.Index) >= len(state.passiveData) || imm.Kind == wasm.InstrMemoryInit && uint64(imm.Index2) >= uint64(state.memoryCount) {
					return integerSummary{}, unsupported("bulk data/memory index")
				}
			case wasm.InstrMemoryCopy, wasm.InstrMemoryFill:
				if uint64(imm.Index) >= uint64(state.memoryCount) || imm.Kind == wasm.InstrMemoryCopy && uint64(imm.Index2) >= uint64(state.memoryCount) {
					return integerSummary{}, unsupported("bulk memory index")
				}
			default:
				return integerSummary{}, unsupported("unsupported prefixed instruction")
			}
			contextUsed = true
			dataOffset := int32((len(state.globals)+1)*8 + int(imm.Index)*16)
			if emit != nil && emit.mode.production {
				dataOffset = int32(imm.Index) * 16
			}
			if imm.Kind == wasm.InstrDataDrop {
				if live && emit != nil {
					emit.dataDrop(dataOffset)
				}
				break
			}
			if state.memory == nil {
				return integerSummary{}, unsupported("bulk instruction without memory")
			}
			dst, src := imm.Index, imm.Index2
			if imm.Kind == wasm.InstrMemoryInit {
				dst, src = imm.Index2, 0
			}
			widths := profile.bulkWidths(imm.Kind, dst, src)
			for i := 2; i >= 0; i-- {
				if err = popWidth(widths[i]); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(uint8(5+i), emit.SpillOffset(h), widths[i])
				}
			}
			if live && emit != nil {
				emit.memoryBulkAt(imm.Kind, dataOffset, dst, src)
			}
		case 0xfb:
			var imm wasm.InstructionImmediate
			if err = profile.classifier.ClassifyInto(&r, op, &imm); err != nil {
				return integerSummary{}, err
			}
			primitiveFunctionTest := state != nil && state.publicReferences && state.sourceFunctions != nil && (imm.Kind == wasm.InstrRefTest || imm.Kind == wasm.InstrRefCast)
			if state == nil || !state.i31Core && !state.gcTypeSubtypingRuntimeCallCast && !state.gcTypeSubtypingRefTestSingle && !primitiveFunctionTest {
				return integerSummary{}, unsupported("GC instruction outside exact i31 profile")
			}
			switch imm.Kind {
			case wasm.InstrBrOnCast, wasm.InstrBrOnCastFail:
				genericRooted := state.gcRootedScalar
				if (!state.gcRefTestAbstract && !state.gcRefTestConcrete && !genericRooted) || !imm.HasHeapType || !imm.HasHeapType2 || uint64(imm.Index) >= uint64(depth) {
					return integerSummary{}, unsupported("branch cast outside exact GC profile")
				}
				if genericRooted {
					if _, ok := referenceTypes.rootedObjectHeap(imm.HeapType); !ok {
						return integerSummary{}, unsupported("branch cast source heap outside generic rooted profile")
					}
				}
				heap := int64(0)
				if genericRooted {
					var ok bool
					if heap, ok = referenceTypes.rootedObjectHeap(imm.HeapType2); !ok {
						return integerSummary{}, unsupported("branch cast target heap outside generic rooted profile")
					}
				} else {
					switch imm.HeapType2.Kind() {
					case wasm.HeapTypeIndex:
						index := imm.HeapType2.Type().Index
						if imm.HeapType2.Type().Rec || state.gcRefTestConcrete && index >= 8 || !state.gcRefTestConcrete && (index < 1 || index > 2) {
							return integerSummary{}, unsupported("branch cast indexed heap outside exact GC profile")
						}
						heap = int64(index)
					case wasm.HeapAbs:
						switch imm.HeapType2.Abs() {
						case wasm.HeapI31:
							heap = -20
						case wasm.HeapStruct:
							heap = -21
						case wasm.HeapArray:
							heap = -22
						default:
							return integerSummary{}, unsupported("branch cast heap outside exact abstract profile")
						}
					default:
						return integerSummary{}, unsupported("branch cast heap encoding outside exact abstract profile")
					}
				}
				fr := &ctrl[depth-1-int(imm.Index)]
				values, references := fr.results, fr.resultRefs
				if fr.kind == 0x03 {
					values, references = fr.params, fr.paramRefs
				}
				if len(values) == 0 || len(references) == 0 || !references[len(values)-1] {
					return integerSummary{}, unsupported("branch cast label must end in a reference")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				prefix := len(values) - 1
				floor := ctrl[depth-1].base
				missing := max(0, prefix-(h-floor))
				if missing != 0 && !ctrl[depth-1].unreachable || h+missing >= len(stack) {
					return integerSummary{}, unsupported("branch cast payload bound/underflow")
				}
				for j := 0; j < prefix; j++ {
					at := h - prefix + j
					ref := references[j]
					if at >= floor && !stackUnknown[at] && (stack[at] != values[j] || stackRefs[at] != ref) {
						return integerSummary{}, unsupported("branch cast payload class")
					}
				}
				if missing != 0 {
					copy(stack[floor+missing:h+missing], stack[floor:h])
					copy(stackRefs[floor+missing:h+missing], stackRefs[floor:h])
					copy(stackUnknown[floor+missing:h+missing], stackUnknown[floor:h])
					h += missing
				}
				for j := 0; j < prefix; j++ {
					at := h - prefix + j
					stack[at], stackRefs[at], stackUnknown[at] = values[j], references[j], false
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcObjectRefTestBranch(h, heap, imm.Cast.TargetNullable)
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
				skip := -1
				if live && emit != nil {
					condition := enc.EQ // successful br_on_cast branches on nonzero.
					if imm.Kind == wasm.InstrBrOnCastFail {
						condition = enc.NE // failed cast branches on zero.
					}
					skip = emit.a.BranchLong(condition, enc.X5, enc.Zero)
				}
				if err = branch(imm.Index, true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					if err = patch(skip, position()); err != nil {
						return integerSummary{}, err
					}
				}
			case wasm.InstrStructNew:
				fieldCount := 3
				var genericFields []wasm.FieldType
				if state.gcRootedScalar {
					var ok bool
					genericFields, ok = referenceTypes.rootedStructFields(imm.Index)
					if !ok {
						return integerSummary{}, unsupported("struct.new outside generic rooted scalar profile")
					}
					fieldCount = len(genericFields)
				} else if state.gcRefTestAbstract && imm.Index == 1 {
					fieldCount = 1
				} else if !state.gcStructBasic || imm.Index != 0 {
					return integerSummary{}, unsupported("struct.new outside exact gc struct basic profile")
				}
				for i := fieldCount - 1; i >= 0; i-- {
					wide := false
					reference := false
					if genericFields != nil {
						storage := genericFields[i].Storage()
						wide = !storage.Packed() && scalarWide(storage.Val())
						reference = referenceTypes.rootedStructFieldReference(imm.Index, uint32(i))
					}
					if reference {
						_, err = popClass(true)
					} else {
						err = popWidth(wide)
					}
					if err != nil {
						return integerSummary{}, err
					}
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcStructAllocation(h, imm.Index, fieldCount, genericFields, stackRefs[:h])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrStructNewDefault:
				genericDefault := state.gcRootedScalar && referenceTypes.rootedStructDefaultable(imm.Index)
				refTestTableNew := state.gcRefTestTable && (imm.Index == 1 || imm.Index == 2) || state.gcRefTestConcrete && imm.Index < 8 || state.gcRefTestAbstract && imm.Index == 1
				if !genericDefault && !refTestTableNew && ((!state.gcRefEq && !state.gcStructGet && !state.gcStructMutation && !state.gcStructBasic) || imm.Index != 0) {
					return integerSummary{}, unsupported("struct.new_default outside exact GC profile")
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcDefaultAllocation(gcStructAllocDefault, h, false, imm.Index, stackRefs[:h])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrStructGet, wasm.InstrStructGetS, wasm.InstrStructGetU:
				genericStorage, genericField := referenceTypes.rootedStructFieldStorage(imm.Index, imm.Index2)
				genericPacked := genericField && genericStorage.Packed()
				genericReference := state.gcRootedScalar && referenceTypes.rootedStructFieldReference(imm.Index, imm.Index2)
				genericGet := state.gcRootedScalar && genericField && ((genericPacked && imm.Kind != wasm.InstrStructGet) || (!genericPacked && imm.Kind == wasm.InstrStructGet))
				genericWide := genericGet && !genericPacked && (scalarWide(genericStorage.Val()) || genericReference)
				regularGet := (state.gcStructGet || state.gcStructMutation) && imm.Index == 0 && imm.Index2 == 0 && imm.Kind == wasm.InstrStructGet
				basicGet := state.gcStructBasic && imm.Index == 0 && imm.Index2 < 2 && imm.Kind == wasm.InstrStructGet
				nullGet := state.gcStructNull && imm.Index == 0 && imm.Index2 == 1
				packedGet := state.gcStructPacked && imm.Index == 0 && imm.Index2 < 4 && imm.Kind != wasm.InstrStructGet
				abstractGet := state.gcRefTestAbstract && imm.Index == 1 && imm.Index2 == 0 && imm.Kind == wasm.InstrStructGetS
				if !genericGet && !regularGet && !basicGet && !nullGet && !packedGet && !abstractGet {
					return integerSummary{}, unsupported("struct.get outside exact gc struct.get profile")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if genericGet {
						helper := gcStructGet
						if genericPacked && imm.Kind == wasm.InstrStructGetS {
							helper = gcStructGetS
						} else if genericPacked {
							helper = gcStructGetU
						}
						emit.gcStructGetScalar(h, imm.Index, imm.Index2, helper, genericWide)
					} else if regularGet {
						emit.gcStructGetField0(h)
					} else if basicGet {
						emit.gcStructGetScalar(h, imm.Index, imm.Index2, gcStructGet, false)
					} else if nullGet {
						emit.gcStructGetScalar(h, imm.Index, imm.Index2, gcStructGet, false)
					} else {
						helper := gcStructGetS
						if imm.Kind == wasm.InstrStructGetU {
							helper = gcStructGetU
						}
						emit.gcStructGetScalar(h, imm.Index, imm.Index2, helper, false)
					}
				}
				if genericReference {
					err = pushReference()
				} else {
					err = push(genericGet && genericWide)
				}
				if err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrStructSet:
				genericSet := state.gcRootedScalar && referenceTypes.mutableStructField(imm.Index, imm.Index2)
				genericStorage, _ := referenceTypes.rootedStructFieldStorage(imm.Index, imm.Index2)
				genericReference := genericSet && referenceTypes.rootedStructFieldReference(imm.Index, imm.Index2)
				genericWide := genericSet && !genericStorage.Packed() && (scalarWide(genericStorage.Val()) || genericReference)
				if !genericSet && !(state.gcStructMutation && imm.Index == 0 && imm.Index2 == 0) && !(state.gcStructNull && imm.Index == 0 && imm.Index2 == 1) && !(state.gcStructPacked && imm.Index == 0 && (imm.Index2 == 1 || imm.Index2 == 3)) && !(state.gcStructBasic && imm.Index == 0 && imm.Index2 == 1) {
					return integerSummary{}, unsupported("struct.set outside exact gc struct profile")
				}
				if genericReference {
					_, err = popClass(true)
				} else {
					err = popWidth(genericWide)
				}
				if err != nil {
					return integerSummary{}, err
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
						emit.gcStructSetScalar(h, imm.Index, imm.Index2, genericWide, stackRefs[:h+2])
					} else {
						emit.gcStructSetScalar(h, imm.Index, imm.Index2, genericWide)
					}
				}
			case wasm.InstrArrayNew:
				genericStorage, _, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericReference := state.gcRootedScalar && referenceTypes.rootedArrayElementReference(imm.Index)
				genericWide := genericArray && !genericStorage.Packed() && (scalarWide(genericStorage.Val()) || genericReference)
				if (!state.gcRootedScalar && !(state.gcArrayUniform && imm.Index == 0) && !(state.gcRefTestAbstract && imm.Index == 2)) || (state.gcRootedScalar && !genericArray) {
					return integerSummary{}, unsupported("array.new outside exact gc array uniform profile")
				}
				if _, err = popClass(false); err != nil { // length
					return integerSummary{}, err
				}
				if genericReference {
					_, err = popClass(true)
				} else {
					err = popWidth(genericWide)
				}
				if err != nil { // uniform value
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcUniformArrayAllocation(h, imm.Index, genericWide, stackRefs[:h])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrArrayNewFixed:
				genericStorage, _, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericFixed := state.gcRootedScalar && genericArray && imm.Index2 <= maxRootedScalarArrayFixed
				genericReference := genericFixed && referenceTypes.rootedArrayElementReference(imm.Index)
				genericWide := genericFixed && !genericStorage.Packed() && (scalarWide(genericStorage.Val()) || genericReference)
				localFixed := state.gcArrayFixedLocal && imm.Index == 0 && imm.Index2 == 3
				officialFixed := state.gcArrayFixedOfficial && (imm.Index == 0 && imm.Index2 == 2 || imm.Index == 1 && imm.Index2 == 3)
				if state.gcRootedScalar && genericArray && imm.Index2 > maxRootedScalarArrayFixed {
					return integerSummary{}, unsupported("generic array.new_fixed exceeds 254-element helper bound")
				}
				if !genericFixed && !localFixed && !officialFixed {
					return integerSummary{}, unsupported("array.new_fixed outside exact gc array fixed local profile")
				}
				for range imm.Index2 {
					if genericReference {
						_, err = popClass(true)
					} else {
						err = popWidth(genericWide)
					}
					if err != nil {
						return integerSummary{}, err
					}
				}
				calls := 1
				if !genericFixed && state.gcArrayFixedOfficial && imm.Index == 1 {
					calls = 3
				}
				callCount += calls
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if !genericFixed && state.gcArrayFixedOfficial && imm.Index == 1 {
						emit.gcFixedArrayAllocation3ViaUniform(h, imm.Index, stackRefs[:h])
					} else {
						emit.gcFixedArrayAllocation(h, imm.Index, imm.Index2, genericWide, stackRefs[:h])
					}
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrArrayNewDefault:
				genericDefault := state.gcRootedScalar && referenceTypes.rootedArrayDefaultable(imm.Index)
				if !genericDefault && ((!state.gcRefEq && !state.gcRefTestAbstract && !state.gcArrayLocal && !state.gcArrayFixedOfficial && !state.gcArrayInitDataWide) || (state.gcRefEq && imm.Index != 2) || (state.gcRefTestAbstract && imm.Index != 2) || (state.gcArrayLocal && imm.Index != 0) || (state.gcArrayFixedOfficial && imm.Index > 1) || (state.gcArrayInitDataWide && imm.Index > 1)) {
					return integerSummary{}, unsupported("array.new_default outside exact GC profile")
				}
				if _, err = popClass(false); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcDefaultAllocation(gcArrayAllocDefault, h, true, imm.Index, stackRefs[:h])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrArrayNewData:
				_, _, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericData := state.gcRootedScalar && genericArray && !referenceTypes.rootedArrayElementReference(imm.Index) && uint64(imm.Index2) < uint64(len(state.passiveData))
				if !genericData && (!(state.gcArrayPackedData || state.gcArrayCopy) || imm.Index > 1 || imm.Index2 != 0) {
					return integerSummary{}, unsupported("array.new_data outside exact packed data profile")
				}
				if _, err = popClass(false); err != nil { // length
					return integerSummary{}, err
				}
				if _, err = popClass(false); err != nil { // source byte offset
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcDataArrayAllocation(h, imm.Index, imm.Index2, stackRefs[:h])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrArrayNewElem:
				_, _, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericElem := state.gcRootedScalar && genericArray && referenceTypes.rootedArrayElementReference(imm.Index) && uint64(imm.Index2) < uint64(state.elementCount)
				if !genericElem && (!state.gcArrayReference || imm.Index < 1 || imm.Index > 4 || imm.Index2 != 0) {
					return integerSummary{}, unsupported("array.new_elem outside exact reference array profile")
				}
				if _, err = popClass(false); err != nil { // length
					return integerSummary{}, err
				}
				if _, err = popClass(false); err != nil { // source element offset
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcElementArrayAllocation(h, imm.Index, imm.Index2, stackRefs[:h])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrArrayInitElem:
				_, genericMutable, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericElem := state.gcRootedScalar && genericArray && genericMutable && referenceTypes.rootedArrayElementReference(imm.Index) && uint64(imm.Index2) < uint64(state.elementCount)
				if !genericElem && (!state.gcArrayInitElem || imm.Index != 2 || imm.Index2 != 0) {
					return integerSummary{}, unsupported("array.init_elem outside exact funcref array profile")
				}
				for i := 0; i < 3; i++ {
					if _, err = popClass(false); err != nil {
						return integerSummary{}, err
					}
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
						emit.gcArrayInitializeElements(h, imm.Index, imm.Index2, stackRefs[:h+4])
					} else {
						emit.gcArrayInitializeElements(h, imm.Index, imm.Index2)
					}
				}
			case wasm.InstrArrayInitData:
				_, genericMutable, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericData := state.gcRootedScalar && genericArray && genericMutable && !referenceTypes.rootedArrayElementReference(imm.Index) && uint64(imm.Index2) < uint64(len(state.passiveData))
				packed := state.gcArrayInitData && !state.gcArrayInitDataWide && (imm.Index == 1 || imm.Index == 2) && imm.Index2 == 0
				wide := state.gcArrayInitDataWide && imm.Index <= 1 && imm.Index2 <= 6
				if !genericData && !packed && !wide {
					return integerSummary{}, unsupported("array.init_data outside exact data-initialization profile")
				}
				for i := 0; i < 3; i++ {
					if _, err = popClass(false); err != nil {
						return integerSummary{}, err
					}
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcArrayInitializeData(h, imm.Index, imm.Index2)
				}
			case wasm.InstrArrayFill:
				genericStorage, genericMutable, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericFill := state.gcRootedScalar && genericArray && genericMutable
				genericReference := genericFill && referenceTypes.rootedArrayElementReference(imm.Index)
				genericWide := genericFill && !genericStorage.Packed() && (scalarWide(genericStorage.Val()) || genericReference)
				if !genericFill && (!state.gcArrayFill || imm.Index != 1) {
					return integerSummary{}, unsupported("array.fill outside exact packed fill profile")
				}
				if _, err = popClass(false); err != nil { // element count
					return integerSummary{}, err
				}
				if genericReference {
					_, err = popClass(true)
				} else {
					err = popWidth(genericWide)
				}
				if err != nil { // fill value
					return integerSummary{}, err
				}
				if _, err = popClass(false); err != nil { // destination element offset
					return integerSummary{}, err
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
						emit.gcArrayFillScalar(h, imm.Index, genericWide, stackRefs[:h+4])
					} else {
						emit.gcArrayFillScalar(h, imm.Index, genericWide)
					}
				}
			case wasm.InstrArrayCopy:
				destinationStorage, destinationMutable, destinationArray := referenceTypes.rootedArrayStorage(imm.Index)
				sourceStorage, _, sourceArray := referenceTypes.rootedArrayStorage(imm.Index2)
				genericCopy := state.gcRootedScalar && destinationArray && destinationMutable && sourceArray && destinationStorage == sourceStorage
				if !genericCopy && (!state.gcArrayCopy || imm.Index > 1 || imm.Index2 > 1) {
					return integerSummary{}, unsupported("array.copy outside exact packed copy profile")
				}
				if _, err = popClass(false); err != nil { // length
					return integerSummary{}, err
				}
				if _, err = popClass(false); err != nil { // source element offset
					return integerSummary{}, err
				}
				if _, err = popClass(true); err != nil { // source array
					return integerSummary{}, err
				}
				if _, err = popClass(false); err != nil { // destination element offset
					return integerSummary{}, err
				}
				if _, err = popClass(true); err != nil { // destination array
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcArrayCopyScalar(h, imm.Index, imm.Index2)
				}
			case wasm.InstrArrayGet, wasm.InstrArrayGetS, wasm.InstrArrayGetU:
				genericStorage, _, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericPacked := genericArray && genericStorage.Packed()
				genericGet := state.gcRootedScalar && genericArray && ((genericPacked && imm.Kind != wasm.InstrArrayGet) || (!genericPacked && imm.Kind == wasm.InstrArrayGet))
				genericReference := genericGet && referenceTypes.rootedArrayElementReference(imm.Index)
				genericWide := genericGet && !genericPacked && (scalarWide(genericStorage.Val()) || genericReference)
				packedGet := (state.gcArrayPackedData && imm.Index <= 1 || state.gcArrayInitData && (imm.Index == 1 || imm.Index == 2) || state.gcArrayFill && imm.Index == 1 || state.gcArrayCopy && imm.Index == 1) && (imm.Kind == wasm.InstrArrayGetS || imm.Kind == wasm.InstrArrayGetU)
				referencePackedGet := state.gcArrayReference && imm.Kind == wasm.InstrArrayGetU && imm.Index == 0
				referenceGet := state.gcArrayReference && imm.Kind == wasm.InstrArrayGet && imm.Index <= 4 || state.gcArrayInitElem && imm.Kind == wasm.InstrArrayGet && imm.Index == 2
				abstractGet := state.gcRefTestAbstract && imm.Kind == wasm.InstrArrayGetU && imm.Index == 2
				if !genericGet && !packedGet && !referencePackedGet && !referenceGet && !abstractGet && ((!state.gcArrayLocal && !state.gcArrayUniform && !state.gcArrayFixedLocal && !state.gcArrayFixedOfficial) || imm.Kind != wasm.InstrArrayGet || (!state.gcArrayFixedOfficial && imm.Index != 0) || (state.gcArrayFixedOfficial && imm.Index > 1)) {
					return integerSummary{}, unsupported("array.get outside exact gc array local profile")
				}
				if _, err = popClass(false); err != nil {
					return integerSummary{}, err
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if referenceGet && imm.Index != 0 {
						emit.gcArrayGetRef(h, imm.Index)
					} else {
						helper := uint32(gcArrayGet)
						if imm.Kind == wasm.InstrArrayGetS {
							helper = gcArrayGetS
						} else if imm.Kind == wasm.InstrArrayGetU {
							helper = gcArrayGetU
						}
						emit.gcArrayGetScalar(h, imm.Index, helper, genericWide)
					}
				}
				if genericReference || referenceGet && imm.Index != 0 {
					err = pushReference()
				} else {
					err = push(genericWide)
				}
				if err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrArraySet:
				genericStorage, genericMutable, genericArray := referenceTypes.rootedArrayStorage(imm.Index)
				genericSet := state.gcRootedScalar && genericArray && genericMutable
				genericReference := genericSet && referenceTypes.rootedArrayElementReference(imm.Index)
				genericWide := genericSet && !genericStorage.Packed() && (scalarWide(genericStorage.Val()) || genericReference)
				referenceSet := state.gcArrayReference && imm.Index == 2
				if !genericSet && !referenceSet && ((!state.gcArrayLocal && !state.gcArrayUniform && !state.gcArrayFixedLocal && !state.gcArrayFixedOfficial && !state.gcArrayPackedData) || (state.gcArrayPackedData && imm.Index != 1) || (!state.gcArrayFixedOfficial && !state.gcArrayPackedData && imm.Index != 0) || (state.gcArrayFixedOfficial && imm.Index != 1)) {
					return integerSummary{}, unsupported("array.set outside exact gc array local profile")
				}
				if genericReference || referenceSet {
					_, err = popClass(true)
				} else {
					err = popWidth(genericWide)
				}
				if err != nil {
					return integerSummary{}, err
				}
				if _, err = popClass(false); err != nil {
					return integerSummary{}, err
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					if referenceSet {
						if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
							emit.gcArraySetRef(h, imm.Index, stackRefs[:h+3])
						} else {
							emit.gcArraySetRef(h, imm.Index)
						}
					} else {
						if emit.functionMutation(imm.Kind, imm.Index, imm.Index2) {
							emit.gcArraySetScalar(h, imm.Index, genericWide, stackRefs[:h+3])
						} else {
							emit.gcArraySetScalar(h, imm.Index, genericWide)
						}
					}
				}
			case wasm.InstrArrayLen:
				if !state.gcRootedScalar && !state.gcRefTestAbstract && !state.gcArrayLocal && !state.gcArrayUniform && !state.gcArrayFixedLocal && !state.gcArrayFixedOfficial && !state.gcArrayPackedData && !state.gcArrayReference {
					return integerSummary{}, unsupported("array.len outside exact gc array local profile")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					emit.gcArrayLength(h)
				}
				if err = push(false); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrRefI31:
				if _, err = popClass(false); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), false)
					emit.i31Wrap()
					emit.Store(emit.SpillOffset(h), 5, true)
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrI31GetS, wasm.InstrI31GetU:
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), true)
					emit.i31Get(imm.Kind == wasm.InstrI31GetS)
					emit.Store(emit.SpillOffset(h), 5, false)
				}
				if err = push(false); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrAnyConvertExtern, wasm.InstrExternConvertAny:
				if state.i31Core && !state.gcRootedScalar && !state.gcRefTestAbstract {
					// Source proof excludes incoming/escaping extern values and
					// collector objects. Internal null/i31 conversions preserve bits.
					if _, err = popClass(true); err != nil {
						return integerSummary{}, err
					}
					if err = pushReference(); err != nil {
						return integerSummary{}, err
					}
					break
				}
				if !state.gcRefTestAbstract && !state.gcRootedScalar {
					return integerSummary{}, unsupported("reference conversion outside exact abstract ref.test profile")
				}
				before := h
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("GC helper call count/slot budget")
				}
				if live && emit != nil {
					helper := uint32(gcAnyConvertExtern)
					if imm.Kind == wasm.InstrExternConvertAny {
						helper = gcExternConvertAny
					}
					emit.gcObjectConversion(h, helper, stackRefs[:before])
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrRefTest:
				if (state.publicReferences || state.gcRootedScalar) && state.sourceFunctions != nil && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec {
					target := imm.HeapType.Type().Index
					if signature, ok := state.sourceFunctions.function(target); ok && primitiveReferenceTargetWithTypes(signature, referenceTypes, false) {
						if state.sourceFunctions.needsSubtypeHelper(target) {
							callCount++
							if callCount > maxFunctionCallSites {
								return integerSummary{}, unsupported("function subtype helper count")
							}
						}
						if _, err = popClass(true); err != nil {
							return integerSummary{}, err
						}
						if live && emit != nil {
							keys, ok := state.sourceFunctions.subtypeKeys(target)
							if !ok {
								return integerSummary{}, unsupported("function reference subtype key bound")
							}
							emit.functionReferenceTest(h, keys, imm.Subopcode == 21, target)
						}
						if err = push(false); err != nil {
							return integerSummary{}, err
						}
						break
					}
				}
				if state.gcTypeSubtypingRefTestSingle {
					if !imm.HasHeapType || imm.HeapType.Kind() != wasm.HeapTypeIndex || imm.HeapType.Type().Rec {
						return integerSummary{}, unsupported("bounded function ref.test type relation")
					}
					target := imm.HeapType.Type().Index
					variant := state.gcTypeSubtypingRefTestVariant
					if variant == 6 {
						targets := [...]uint32{0, 2, 1, 3}
						if refTestCount >= len(targets) || target != targets[refTestCount] {
							return integerSummary{}, unsupported("paired function ref.test sequence")
						}
					} else if variant == 7 {
						targets := [...]uint32{0, 2, 0, 2, 4, 6, 5, 7}
						if refTestCount >= len(targets) || target != targets[refTestCount] {
							return integerSummary{}, unsupported("full multi function ref.test sequence")
						}
					}
					validTarget := (variant > 0 && variant < 4 && target == 4) ||
						(variant == 4 && target == 0) ||
						(variant == 5 && (target == 0 || target == 4)) ||
						(variant == 6 && target < 4) ||
						(variant == 7 && target < 8) ||
						(variant == 8 && target == 0) ||
						(variant == 9 && target == 2)
					accepted := uint32(6)
					if variant == 3 || variant == 4 {
						accepted = 4
					} else if variant == 5 {
						accepted = 8
					} else if variant == 6 {
						accepted = target & 1
					} else if variant == 7 {
						accepted = 4 + uint32(refTestCount/2&1)
					} else if variant == 8 {
						accepted = 0
					} else if variant == 9 {
						accepted = 2
					}
					if !validTarget || int(accepted) >= len(state.types) {
						return integerSummary{}, unsupported("bounded function ref.test type relation")
					}
					if _, err = popClass(true); err != nil {
						return integerSummary{}, err
					}
					if live && emit != nil {
						if state.sourceFunctions == nil {
							return integerSummary{}, unsupported("function ref.test requires its source type graph")
						}
						keys, ok := state.sourceFunctions.subtypeKeys(target)
						if !ok {
							return integerSummary{}, unsupported("function ref.test subtype key bound")
						}
						emit.functionReferenceTest(h, keys, imm.Subopcode == 21, target)
					}
					refTestCount++
					if err = push(false); err != nil {
						return integerSummary{}, err
					}
					break
				}
				genericHeap := state.gcRootedScalar && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec &&
					(referenceTypes.rootedStruct(imm.HeapType.Type().Index) || referenceTypes.rootedArray(imm.HeapType.Type().Index))
				concreteHeap := (state.gcRefTestConcrete && imm.HasHeapType && (imm.HeapType == wasm.AbsHeap(wasm.HeapStruct) || imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec && imm.HeapType.Type().Index < 8)) || genericHeap
				tableHeap := state.gcRefTestTable && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec && imm.HeapType.Type().Index <= 2
				genericAbstractHeap := state.gcRootedScalar && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapAbs
				if genericAbstractHeap {
					switch imm.HeapType.Abs() {
					case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone, wasm.HeapFunc, wasm.HeapNoFunc, wasm.HeapExtern, wasm.HeapNoExtern:
					default:
						genericAbstractHeap = false
					}
				}
				abstractHeap := state.gcRefTestAbstract && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapAbs || genericAbstractHeap
				if abstractHeap {
					switch imm.HeapType.Abs() {
					case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone, wasm.HeapFunc, wasm.HeapNoFunc, wasm.HeapExtern, wasm.HeapNoExtern:
					default:
						abstractHeap = false
					}
				}
				if concreteHeap || tableHeap || abstractHeap {
					if _, err = popClass(true); err != nil {
						return integerSummary{}, err
					}
					heap := int64(0)
					if imm.HeapType.Kind() == wasm.HeapTypeIndex {
						heap = int64(imm.HeapType.Type().Index)
					} else {
						switch imm.HeapType.Abs() {
						case wasm.HeapNone:
							heap = -15
						case wasm.HeapAny:
							heap = -18
						case wasm.HeapEq:
							heap = -19
						case wasm.HeapI31:
							heap = -20
						case wasm.HeapStruct:
							heap = -21
						case wasm.HeapArray:
							heap = -22
						case wasm.HeapFunc:
							heap = -16
						case wasm.HeapNoFunc:
							heap = -13
						case wasm.HeapExtern:
							heap = -17
						case wasm.HeapNoExtern:
							heap = -14
						}
					}
					objectHeap := concreteHeap || tableHeap || heap == -15 || heap <= -18
					if objectHeap {
						callCount++
						if callCount > maxFunctionCallSites {
							return integerSummary{}, unsupported("GC helper call count/slot budget")
						}
					}
					if live && emit != nil {
						if objectHeap {
							emit.gcObjectRefTest(h, heap, imm.Subopcode == 21)
						} else {
							emit.abstractReferenceTest(h, heap, imm.Subopcode == 21)
						}
					}
					if err = push(false); err != nil {
						return integerSummary{}, err
					}
					break
				}
				if !state.i31Core || !imm.HasHeapType || imm.HeapType.Kind() != wasm.HeapAbs {
					return integerSummary{}, unsupported("ref.test outside exact i31 profile")
				}
				heap := imm.HeapType.Abs()
				if heap != wasm.HeapAny && heap != wasm.HeapEq && heap != wasm.HeapI31 && heap != wasm.HeapStruct && heap != wasm.HeapArray && heap != wasm.HeapNone {
					return integerSummary{}, unsupported("ref.test heap outside exact i31 profile")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), true)
					emit.i31Test(imm.Subopcode == 21, heap)
					emit.Store(emit.SpillOffset(h), 5, false)
				}
				if err = push(false); err != nil {
					return integerSummary{}, err
				}
			case wasm.InstrRefCast:
				if (state.publicReferences || state.gcRootedScalar) && state.sourceFunctions != nil && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec {
					target := imm.HeapType.Type().Index
					if signature, ok := state.sourceFunctions.function(target); ok && primitiveReferenceTargetWithTypes(signature, referenceTypes, false) {
						if state.sourceFunctions.needsSubtypeHelper(target) {
							callCount++
							if callCount > maxFunctionCallSites {
								return integerSummary{}, unsupported("function subtype helper count")
							}
						}
						if _, err = popClass(true); err != nil {
							return integerSummary{}, err
						}
						if live && emit != nil {
							keys, ok := state.sourceFunctions.subtypeKeys(target)
							if !ok {
								return integerSummary{}, unsupported("function reference subtype key bound")
							}
							emit.functionReferenceCast(h, keys, imm.Subopcode == 23, target)
						}
						if err = pushReference(); err != nil {
							return integerSummary{}, err
						}
						break
					}
				}
				if state.gcTypeSubtypingRuntimeCallCast && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec && imm.HeapType.Type().Index < 3 {
					if _, err = popClass(true); err != nil {
						return integerSummary{}, err
					}
					target := imm.HeapType.Type().Index
					if live && emit != nil {
						keys := []uint64{state.types[target].key}
						if state.sourceFunctions != nil {
							var ok bool
							keys, ok = state.sourceFunctions.subtypeKeys(target)
							if !ok {
								return integerSummary{}, unsupported("function ref.cast subtype key bound")
							}
						}
						emit.functionReferenceCast(h, keys, imm.Subopcode == 23, target)
					}
					if err = pushReference(); err != nil {
						return integerSummary{}, err
					}
					break
				}
				genericHeap := state.gcRootedScalar && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec &&
					(referenceTypes.rootedStruct(imm.HeapType.Type().Index) || referenceTypes.rootedArray(imm.HeapType.Type().Index))
				if (state.gcRefTestConcrete && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapTypeIndex && !imm.HeapType.Type().Rec && imm.HeapType.Type().Index < 8) || genericHeap {
					heap := int64(imm.HeapType.Type().Index)
					if _, err = popClass(true); err != nil {
						return integerSummary{}, err
					}
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("GC helper call count/slot budget")
					}
					if live && emit != nil {
						emit.gcObjectRefCast(h, heap, imm.Subopcode == 23, imm.Cast.SourceNullable)
					}
					if err = pushReference(); err != nil {
						return integerSummary{}, err
					}
					break
				}
				genericAbstractHeap := state.gcRootedScalar && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapAbs
				if genericAbstractHeap {
					switch imm.HeapType.Abs() {
					case wasm.HeapAny, wasm.HeapEq, wasm.HeapI31, wasm.HeapStruct, wasm.HeapArray, wasm.HeapNone:
					default:
						genericAbstractHeap = false
					}
				}
				if state.gcRefTestAbstract && imm.HasHeapType && imm.HeapType.Kind() == wasm.HeapAbs || genericAbstractHeap {
					heap := int64(0)
					switch imm.HeapType.Abs() {
					case wasm.HeapNone:
						heap = -15
					case wasm.HeapAny:
						heap = -18
					case wasm.HeapEq:
						heap = -19
					case wasm.HeapI31:
						heap = -20
					case wasm.HeapStruct:
						heap = -21
					case wasm.HeapArray:
						heap = -22
					default:
						return integerSummary{}, unsupported("ref.cast heap outside exact abstract profile")
					}
					if _, err = popClass(true); err != nil {
						return integerSummary{}, err
					}
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("GC helper call count/slot budget")
					}
					if live && emit != nil {
						emit.gcObjectRefCast(h, heap, imm.Subopcode == 23, imm.Cast.SourceNullable)
					}
					if err = pushReference(); err != nil {
						return integerSummary{}, err
					}
					break
				}
				if state.gcRootedScalar {
					return integerSummary{}, unsupported("ref.cast heap outside generic rooted profile")
				}
				if _, err = popClass(true); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), true)
					emit.i31CastHeap(imm.Subopcode == 23, imm.HeapType.Abs())
					emit.Store(emit.SpillOffset(h), 5, true)
				}
				if err = pushReference(); err != nil {
					return integerSummary{}, err
				}
			default:
				return integerSummary{}, unsupported("unsupported GC instruction in exact i31 profile")
			}
		case 0xfe:
			d, e := shared.DecodeAtomic(&r)
			if e != nil {
				return integerSummary{}, e
			}
			if state == nil || !state.production {
				return integerSummary{}, unsupported("atomics require production memory ABI")
			}
			if d.Class == shared.AtomicFence {
				if live && emit != nil {
					emit.atomicFence()
				}
				break
			}
			if state.memoryCount != 1 || len(state.memories) != 1 || state.memories[0].Limits.Addr64 || d.MemoryIndex != 0 || uint32(d.Size) != uint32(1)<<d.Align {
				return integerSummary{}, unsupported("atomic memory32 index/alignment profile")
			}
			var operands [3]bool
			count := 1
			switch d.Class {
			case shared.AtomicStore, shared.AtomicRMW:
				count = 2
				operands[1] = d.ResultSize == 8
			case shared.AtomicCmpxchg:
				count = 3
				operands[1], operands[2] = d.ResultSize == 8, d.ResultSize == 8
			case shared.AtomicNotify:
				count = 2
			case shared.AtomicWait:
				count = 3
				operands[1], operands[2] = d.Size == 8, true
			}
			if e = match(operands[:count], nil, false, true); e != nil {
				return integerSummary{}, e
			}
			h -= count
			contextUsed = true
			if d.Class == shared.AtomicNotify || d.Class == shared.AtomicWait {
				if !state.foreignTableCalls {
					return integerSummary{}, unsupported("atomic wait requires cooperative host bridge")
				}
				callCount++
				if callCount > maxFunctionCallSites {
					return integerSummary{}, unsupported("atomic helper call count bound")
				}
				if live && emit != nil {
					emit.atomicWaitCall(d, h, emit.SpillOffset)
				}
			} else if live && emit != nil {
				emit.atomicMemory(d, h, emit.SpillOffset)
			}
			if d.Class != shared.AtomicStore {
				if e = push(d.ResultSize == 8); e != nil {
					return integerSummary{}, e
				}
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x38, 0x39, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x40:
			if !floating && (op == 0x2a || op == 0x2b || op == 0x38 || op == 0x39) {
				return integerSummary{}, unsupported("FP memory outside production")
			}
			if state == nil || state.memory == nil {
				return integerSummary{}, unsupported("memory instruction without memory")
			}
			contextUsed = true
			var imm wasm.InstructionImmediate
			if err = profile.classifier.ClassifyInto(&r, op, &imm); err != nil {
				return integerSummary{}, err
			}
			memoryIndex := imm.MemIndex
			if op == 0x3f || op == 0x40 {
				memoryIndex = imm.Index
			}
			if uint64(memoryIndex) >= uint64(state.memoryCount) || !state.indexedMemories && (memoryIndex != 0 || imm.HasMemIndex) {
				return integerSummary{}, unsupported("nonzero memory index")
			}
			address64 := profile.wide(memoryIndex)
			if op == 0x3f || op == 0x40 {
				if op == 0x40 {
					if err = popWidth(address64); err != nil {
						return integerSummary{}, err
					}
				}
				if op == 0x40 && state.memories[memoryIndex].Shared {
					if !state.foreignTableCalls {
						return integerSummary{}, unsupported("shared grow requires cooperative host bridge")
					}
					callCount++
					if callCount > maxFunctionCallSites {
						return integerSummary{}, unsupported("shared grow helper call bound")
					}
				}
				if live && emit != nil {
					if op == 0x40 {
						emit.Load(5, emit.SpillOffset(h), address64)
					}
					emit.memorySizeGrowTypedAt(memoryIndex, op == 0x40, address64)
					emit.Store(emit.SpillOffset(h), 5, address64)
				}
				if err = push(address64); err != nil {
					return integerSummary{}, err
				}
			} else {
				size, w, signed, store, ok := memoryOpcode(op)
				if !ok {
					return integerSummary{}, unsupported("noninteger memory access")
				}
				if store {
					if err = popWidth(w); err != nil {
						return integerSummary{}, err
					}
					if live && emit != nil {
						emit.Load(6, emit.SpillOffset(h), w)
					}
				}
				if err = popWidth(address64); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), address64)
					emit.memoryAccessTypedAt(memoryIndex, imm.MemOffset, size, w, signed, store, address64)
					if !store {
						emit.Store(emit.SpillOffset(h), 5, w)
					}
				}
				if !store {
					if err = push(w); err != nil {
						return integerSummary{}, err
					}
				}
			}

		case 0x43, 0x44:
			if !floating {
				return integerSummary{}, unsupported("FP constant outside production")
			}
			w := op == 0x44
			var v uint64
			if w {
				v, err = r.LEU64()
			} else {
				var x uint32
				x, err = r.LEU32()
				v = uint64(x)
			}
			if err != nil {
				return integerSummary{}, err
			}
			if live && emit != nil {
				emit.Constant(5, int64(v), w)
				emit.Store(emit.SpillOffset(h), 5, w)
			}
			if err = push(w); err != nil {
				return integerSummary{}, err
			}
		case 0x41, 0x42:
			w := op == 0x42
			var v int64
			if w {
				v, err = r.I64()
			} else {
				var x int32
				x, err = r.I32()
				v = int64(x)
			}
			if err != nil {
				return integerSummary{}, err
			}
			if live && emit != nil {
				if useExpressions {
					emit.pushExpression(h, shared.ExpressionConstant, w, v)
				} else {
					emit.Constant(5, v, w)
					emit.Store(emit.SpillOffset(h), 5, w)
				}
			}
			if err = push(w); err != nil {
				return integerSummary{}, err
			}
		default:
			if w, unary, resultWide, ok := floatOpcode(op); ok && floating {
				if !unary {
					if _, err = pop(); err != nil {
						return integerSummary{}, err
					}
					if live && emit != nil {
						emit.Load(6, emit.SpillOffset(h), w)
					}
				}
				if _, err = pop(); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil {
					emit.Load(5, emit.SpillOffset(h), w)
					emit.floatOperation(op)
					emit.Store(emit.SpillOffset(h), 5, resultWide)
				}
				if err = push(resultWide); err != nil {
					return integerSummary{}, err
				}
				continue
			}
			operation, w, unary, resultWide, ok := integerOpcode(op)
			if !ok {
				return integerSummary{}, unsupported(fmt.Sprintf("integer opcode 0x%x", op))
			}
			expression := useExpressions && tapeInstruction(op)
			if !unary {
				if _, err = pop(); err != nil {
					return integerSummary{}, err
				}
				if live && emit != nil && !expression {
					emit.Load(6, emit.SpillOffset(h), w)
				}
			}
			if _, err = pop(); err != nil {
				return integerSummary{}, err
			}
			if live && emit != nil {
				if expression {
					emit.binaryExpression(operation, w, resultWide, h, spillHome, false)
				} else {
					emit.Load(5, emit.SpillOffset(h), w)
					emit.operation(operation, w, unary, resultWide)
					emit.Store(emit.SpillOffset(h), 5, resultWide)
				}
			}
			if err = push(resultWide); err != nil {
				return integerSummary{}, err
			}
		}
	}
	if r.HasNext() {
		return integerSummary{}, fmt.Errorf("rv64: trailing validated bytecode")
	}
	return integerSummary{maxStack: peak, context: contextUsed, calls: callCount, tableBridgeBytes: tableBridgeBytes, importTails: importTails}, nil
}

func integerOpcode(op byte) (shared.IntOp, bool, bool, bool, bool) {
	if o, w, ok := shared.ScalarOpcode(op); ok {
		return o, w, false, w && !(o >= shared.IntEq && o <= shared.IntGeU), true
	}
	switch op {
	case 0x45:
		return shared.IntEqz, false, true, false, true
	case 0x50:
		return shared.IntEqz, true, true, false, true
	case 0x67, 0x68, 0x69:
		return []shared.IntOp{shared.IntClz, shared.IntCtz, shared.IntPopcnt}[op-0x67], false, true, false, true
	case 0x79, 0x7a, 0x7b:
		return []shared.IntOp{shared.IntClz, shared.IntCtz, shared.IntPopcnt}[op-0x79], true, true, true, true
	case 0x6d, 0x6e, 0x6f, 0x70:
		return []shared.IntOp{shared.IntDivS, shared.IntDivU, shared.IntRemS, shared.IntRemU}[op-0x6d], false, false, false, true
	case 0x7f, 0x80, 0x81, 0x82:
		return []shared.IntOp{shared.IntDivS, shared.IntDivU, shared.IntRemS, shared.IntRemU}[op-0x7f], true, false, true, true
	case 0x77, 0x78:
		return []shared.IntOp{shared.IntRotl, shared.IntRotr}[op-0x77], false, false, false, true
	case 0x89, 0x8a:
		return []shared.IntOp{shared.IntRotl, shared.IntRotr}[op-0x89], true, false, true, true
	case 0xa7:
		return shared.IntWrap, true, true, false, true
	case 0xac:
		return shared.IntSExt32, false, true, true, true
	case 0xad:
		return shared.IntZExt32, false, true, true, true
	case 0xc0, 0xc1:
		return []shared.IntOp{shared.IntSExt8, shared.IntSExt16}[op-0xc0], false, true, false, true
	case 0xc2, 0xc3, 0xc4:
		return []shared.IntOp{shared.IntSExt8, shared.IntSExt16, shared.IntSExt32}[op-0xc2], true, true, true, true
	}
	return 0, false, false, false, false
}

func (f *integerEmitter) trap(code, site int) {
	f.traps = append(f.traps, integerTrap{site: site, code: code, sourcePC: f.sourcePC})
}
func (f *integerEmitter) operation(op shared.IntOp, w, unary, resultWide bool) {
	if !unary {
		switch op {
		case shared.IntDivS, shared.IntDivU, shared.IntRemS, shared.IntRemU:
			f.trap(TrapDivideByZero, f.a.BranchLong(enc.EQ, enc.X6, enc.Zero))
			if op == shared.IntDivS {
				min := int64(-1 << 63)
				if !w {
					min = -1 << 31
				}
				f.Constant(7, min, w)
				skip := f.a.BranchLong(enc.NE, enc.X5, enc.X7)
				f.Constant(7, -1, w)
				f.trap(TrapIntegerOverflow, f.a.BranchLong(enc.EQ, enc.X6, enc.X7))
				if e := f.Patch(skip, f.Position()); e != nil {
					f.err = e
				}
			}
			if w {
				switch op {
				case shared.IntDivS:
					f.a.Div(enc.X5, enc.X5, enc.X6)
				case shared.IntDivU:
					f.a.Divu(enc.X5, enc.X5, enc.X6)
				case shared.IntRemS:
					f.a.Rem(enc.X5, enc.X5, enc.X6)
				case shared.IntRemU:
					f.a.Remu(enc.X5, enc.X5, enc.X6)
				}
			} else {
				switch op {
				case shared.IntDivS:
					f.a.Divw(enc.X5, enc.X5, enc.X6)
				case shared.IntDivU:
					f.a.Divuw(enc.X5, enc.X5, enc.X6)
				case shared.IntRemS:
					f.a.Remw(enc.X5, enc.X5, enc.X6)
				case shared.IntRemU:
					f.a.Remuw(enc.X5, enc.X5, enc.X6)
				}
			}
		case shared.IntRotl, shared.IntRotr:
			f.a.Sub(enc.X28, enc.Zero, enc.X6)
			if w {
				if op == shared.IntRotl {
					f.a.Sll(enc.X7, enc.X5, enc.X6)
					f.a.Srl(enc.X28, enc.X5, enc.X28)
				} else {
					f.a.Srl(enc.X7, enc.X5, enc.X6)
					f.a.Sll(enc.X28, enc.X5, enc.X28)
				}
			} else {
				if op == shared.IntRotl {
					f.a.Sllw(enc.X7, enc.X5, enc.X6)
					f.a.Srlw(enc.X28, enc.X5, enc.X28)
				} else {
					f.a.Srlw(enc.X7, enc.X5, enc.X6)
					f.a.Sllw(enc.X28, enc.X5, enc.X28)
				}
			}
			f.a.Or(enc.X5, enc.X7, enc.X28)
		default:
			f.Binary(op, w, 5, 5, shared.ScalarOperand{Kind: shared.ScalarRegister, Reg: 6})
		}
	} else {
		switch op {
		case shared.IntEqz:
			f.a.Sltiu(enc.X5, enc.X5, 1)
		case shared.IntWrap, shared.IntZExt32:
			f.NormalizeI32(5)
		case shared.IntSExt8:
			f.a.Slli(enc.X5, enc.X5, 56)
			f.a.Srai(enc.X5, enc.X5, 56)
		case shared.IntSExt16:
			f.a.Slli(enc.X5, enc.X5, 48)
			f.a.Srai(enc.X5, enc.X5, 48)
		case shared.IntSExt32:
			f.a.Addiw(enc.X5, enc.X5, 0)
		case shared.IntClz, shared.IntCtz, shared.IntPopcnt:
			width := 32
			if w {
				width = 64
			}
			initial := width
			if op == shared.IntPopcnt {
				initial = 0
			}
			f.Constant(7, int64(initial), true)
			done := f.a.BranchLong(enc.EQ, enc.X5, enc.Zero)
			f.Constant(7, 0, true)
			start := f.Position()
			if op == shared.IntPopcnt {
				f.a.Addi(enc.X6, enc.X5, -1)
				f.a.And(enc.X5, enc.X5, enc.X6)
				f.a.Addi(enc.X7, enc.X7, 1)
				again := f.a.BranchLong(enc.NE, enc.X5, enc.Zero)
				if e := f.Patch(again, start); e != nil {
					f.err = e
				}
			} else {
				if op == shared.IntClz {
					f.a.Srli(enc.X6, enc.X5, uint8(width-1))
				} else {
					f.a.Addi(enc.X28, enc.Zero, 1)
					f.a.And(enc.X6, enc.X5, enc.X28)
				}
				stop := f.a.BranchLong(enc.NE, enc.X6, enc.Zero)
				if op == shared.IntClz {
					f.a.Slli(enc.X5, enc.X5, 1)
					if !w {
						f.NormalizeI32(5)
					}
				} else {
					f.a.Srli(enc.X5, enc.X5, 1)
				}
				f.a.Addi(enc.X7, enc.X7, 1)
				back := f.Jump()
				if e := f.Patch(back, start); e != nil {
					f.err = e
				}
				if e := f.Patch(stop, f.Position()); e != nil {
					f.err = e
				}
			}
			if e := f.Patch(done, f.Position()); e != nil {
				f.err = e
			}
			f.Move(5, 7, true)
		default:
			f.err = fmt.Errorf("rv64: unsupported integer unary %d", op)
		}
	}
	if !resultWide {
		f.NormalizeI32(5)
	}
}

func compileIntegerMode(fn *wasm.Func, ft *wasm.CompType, state *moduleState, summary integerSummary, mode emissionMode) ([]byte, FunctionInfo, []directCall, error) {
	return emitIntegerFunction(fn, ft, state, summary, mode, nil)
}

func emitIntegerFunction(fn *wasm.Func, ft *wasm.CompType, state *moduleState, summary integerSummary, mode emissionMode, codeScratch []byte) ([]byte, FunctionInfo, []directCall, error) {
	functionRefs := state != nil && state.referenceFunctions
	if functionRefs != mode.referenceFunctions || functionRefs && (!mode.production || state.localTailCalls != mode.localTailCalls) {
		return nil, FunctionInfo{}, nil, unsupported("reference function admission/emission mode mismatch")
	}

	if mode.localTailCalls && (!mode.production || !mode.interruptible) {
		return nil, FunctionInfo{}, nil, unsupported("local tails require cooperative production")
	}
	if mode.foreignTableCalls && summary.tableBridgeBytes > MaxCodeBytes-(64<<10) {
		return nil, FunctionInfo{}, nil, unsupported("foreign table bridge admission bound")
	}
	localCount, err := integerLocalCount(fn, ft, mode.production && mode.foreignTableCalls)
	if err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	var localWidths [256]bool
	widths := localWidths[:]
	if localCount > len(widths) {
		widths = make([]bool, localCount)
	}
	referenceTypes := internalReferenceTypes{}
	if state != nil {
		referenceTypes.exception = state.exceptionModule != nil
		referenceTypes.publicReferences = state.publicReferences
		referenceTypes.scalar = state.types
		if state.sourceFunctions != nil {
			referenceTypes.sourceDirectory = *state.sourceFunctions
		}
		referenceTypes.rootedDirectory = state.recTypeDir
		referenceTypes.declarationExtern = state.declarationExternRefs
		referenceTypes.executionExtern = state.core3RefIsNullExecution
		referenceTypes.declarationNonNullExtern = state.declarationNonnullRefs
		referenceTypes.publicReferenceCarriers = state.publicReferenceCarriers
		referenceTypes.i31 = state.i31Core
		referenceTypes.gcArrayFixedOfficial = state.gcArrayFixedOfficial
		referenceTypes.gcArrayPackedData = state.gcArrayPackedData
		referenceTypes.gcArrayReference = state.gcArrayReference
		referenceTypes.gcArrayInitElem = state.gcArrayInitElem
		referenceTypes.gcArrayInitData = state.gcArrayInitData
		referenceTypes.gcArrayFill = state.gcArrayFill
		referenceTypes.gcArrayCopy = state.gcArrayCopy
		referenceTypes.gcStructNull = state.gcStructNull
		referenceTypes.gcStructMutation = state.gcStructMutation
		referenceTypes.gcRefTestTable = state.gcRefTestTable
		referenceTypes.gcRefTestConcrete = state.gcRefTestConcrete
		referenceTypes.gcRefTestAbstract = state.gcRefTestAbstract
		referenceTypes.gcBrOnCastNullability = state.gcBrOnCastNullability
		referenceTypes.gcStructPacked = state.gcStructPacked
		referenceTypes.gcStructBasic = state.gcStructBasic
		referenceTypes.gcTypeSubtypingRecursiveFunctions = state.gcTypeSubtypingRecursiveFunctions
		referenceTypes.gcTypeSubtypingRefFuncGlobals = state.gcTypeSubtypingRefFuncGlobals
		referenceTypes.gcTypeSubtypingRuntimeCallCast = state.gcTypeSubtypingRuntimeCallCast
		referenceTypes.gcTypeSubtypingFinalityCallCast = state.gcTypeSubtypingFinalityCallCast
		referenceTypes.gcTypeSubtypingDuplicateRecursive = state.gcTypeSubtypingDuplicateRecursive
		referenceTypes.gcRootedScalar = state.gcRootedScalar
	}
	n := len(ft.Params)
	for i, t := range ft.Params {
		widths[i] = scalarWide(t) || (functionRefs || state.gcRootedScalar || state.i31Core || state.exceptionModule != nil) && t.Kind() == wasm.ValRef
	}
	for _, run := range fn.Locals.Runs {
		for i := uint32(0); i < run.Count; i++ {
			widths[n] = scalarWide(run.Type) || internalFunctionReferenceWithTypes(run.Type, true, referenceTypes)
			n++
		}
	}
	f := integerEmitter{target: target{nlocals: n, mode: mode}, gcFrameRoots: mode.gcFrameRoots}
	f.a.B = codeScratch
	if regallocCheckEnabled {
		defer f.checkEndLifetimes()
	}
	if summary.calls != 0 {
		f.header = callFrameHeader
	}
	reservedSlots := summary.maxStack
	if state != nil && state.exceptionModule != nil {
		if !mode.production || !mode.invocationContext {
			return nil, FunctionInfo{}, nil, unsupported("EH requires the invocation context ABI")
		}
		f.header = callFrameHeader
		var err error
		f.exception, err = newExceptionFrame(state.exceptionModule, fn, f.LocalOffset(n))
		if err != nil {
			return nil, FunctionInfo{}, nil, err
		}
		reservedSlots += f.exception.slots()
		f.spillPrefix = int32(f.exception.slots() * 8)
	}
	collectorModule := mode.tableModuleSource
	if collectorModule == nil {
		collectorModule = mode.exceptionModule
	}
	if err := f.prepareCollectorOperands(collectorModule, fn, false); err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	frame, err := checkedFrameBytes(f.frameHeader(), n, reservedSlots)
	if err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	f.frameBytes = frame
	if f.gcFrameRoots != nil {
		f.gcFrameRoots.ResetSafepoints()
		f.gcFrameRoots.ResetCallsites()
		f.gcFrameRoots.FrameBytes = uint32(frame)
		if !f.gcFrameRoots.Candidate || !f.gcFrameRoots.Exact || !f.gcFrameRoots.ValidLiveMasks() {
			return nil, FunctionInfo{}, nil, unsupported("invalid GC frame-root plan")
		}
		previous := uint32(0)
		for i, root := range f.gcFrameRoots.Locals {
			if uint64(root.Index) >= uint64(n) || i != 0 && root.Index <= previous || shared.GCFrameRootOffset(root.Offset) != uint32(f.LocalOffset(int(root.Index))) || uint64(shared.GCFrameRootOffset(root.Offset)) > uint64(frame-8) || root.Offset&shared.GCFrameFuncRefRootFlag != 0 && !mode.functionEnvironmentRoots() || root.Offset&shared.GCFrameExternRefRootFlag != 0 && !mode.opaqueExternRoots() {
				f.gcFrameRoots.Exact = false
				return nil, FunctionInfo{}, nil, unsupported("invalid GC frame-root local home")
			}
			previous = root.Index
		}
	}
	f.initializeExceptionRoots()
	actual, err := walkInteger(fn, ft, state, &f)
	if err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	if actual != summary {
		return nil, FunctionInfo{}, nil, fmt.Errorf("rv64: integer admission changed")
	}
	if f.gcFrameRoots != nil && (!f.gcFrameRoots.Exact || f.gcFrameRoots.SafepointCount()+int(f.gcDeadAllocations) != f.gcFrameRoots.AllocationMaskCount() || f.gcFrameRoots.CallsiteCount()+int(f.gcDeadCalls) != f.gcFrameRoots.CallMaskCount()) {
		return nil, FunctionInfo{}, nil, unsupported("incomplete GC frame-root safepoints")
	}
	if !finalizeGCFrameRootMasks(f.gcFrameRoots, f.gcDeadAllocations, f.gcDeadCalls) {
		return nil, FunctionInfo{}, nil, unsupported("invalid dead GC frame-root masks")
	}
	f.profileUnknown()
	exits := []int{f.Jump()}
	if mode.production {
		for _, tr := range f.traps {
			if err = f.Patch(tr.site, f.Position()); err != nil {
				return nil, FunctionInfo{}, nil, err
			}
			f.profileCold(tr.sourcePC)
			f.emitProductionTrap(productionTrapCode(tr.code), tr.sourcePC)
		}
	} else {
		for code := TrapUnreachable; code <= TrapMemoryBounds; code++ {
			pos := f.Position()
			used := false
			for _, tr := range f.traps {
				if tr.code == code {
					if err = f.Patch(tr.site, pos); err != nil {
						return nil, FunctionInfo{}, nil, err
					}
					used = true
				}
			}
			if used {
				f.Constant(5, int64(code), false)
				f.a.Sw(enc.X5, enc.X12, 0)
				f.Constant(10, 0, true)
				exits = append(exits, f.Jump())
			}
		}
	}
	f.profileUnknown()
	if len(f.propagate) != 0 {
		for _, site := range f.propagate {
			if err = f.Patch(site, f.Position()); err != nil {
				return nil, FunctionInfo{}, nil, err
			}
		}
		// Preserve the callee's trap code and serialized cell; just unwind.
		f.Constant(10, 0, true)
	}
	for _, site := range exits {
		if err = f.Patch(site, f.Position()); err != nil {
			return nil, FunctionInfo{}, nil, err
		}
	}
	if f.err != nil {
		return nil, FunctionInfo{}, nil, f.err
	}
	if f.a.Err() != nil {
		return nil, FunctionInfo{}, nil, f.a.Err()
	}
	if err := f.finishProfileBody(); err != nil {
		return nil, FunctionInfo{}, nil, err
	}
	info := FunctionInfo{Params: len(ft.Params), Results: len(ft.Results), SpillSlots: summary.maxStack, Result64: len(ft.Results) == 1 && (scalarWide(ft.Results[0]) || (functionRefs || state.gcRootedScalar || state.i31Core || state.exceptionModule != nil) && ft.Results[0].Kind() == wasm.ValRef), Fallback: true, FrameHeaderBytes: f.frameHeader(), DirectCalls: len(f.calls), mode: mode}
	contextOffset := -1
	if summary.context {
		contextOffset = -8
	}
	code, info, err := frameOwnedFunction(f.a.B, widths[:n], len(ft.Params), reservedSlots, true, contextOffset, info, f.calls)
	if err == nil && info.FrameBytes != f.frameBytes {
		return nil, FunctionInfo{}, nil, fmt.Errorf("rv64: tail frame layout changed")
	}
	if err == nil && mode.foreignTableCalls && len(code) > MaxCodeBytes {
		return nil, FunctionInfo{}, nil, unsupported("foreign table function image bound")
	}
	return code, info, f.calls, err
}
