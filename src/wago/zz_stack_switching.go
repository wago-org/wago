// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone

package wago

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// moduleUsesStackSwitching reports whether m declares a continuation type,
// references cont/nocont heap types, or contains any stack-switching opcode.
func moduleUsesStackSwitching(m *wasm.Module) bool {
	if m == nil {
		return false
	}
	for i := range m.Types {
		for j := range m.Types[i].SubTypes {
			if m.Types[i].SubTypes[j].Comp.Kind == wasm.CompCont {
				return true
			}
		}
	}
	return false
}

type stackSwitchingModule struct {
	mod       *wasm.Module
	flatTypes []wasm.SubType
	funcTypes []uint32
	tagTypes  []uint32
	funcBody  [][]wasm.Instruction
	exports   map[string]wasm.Export
}

func compileStackSwitchingModule(cfg *RuntimeConfig, wasmBytes []byte, m *wasm.Module) (*Compiled, error) {
	// Re-decode with full AST bodies so every instruction (including nested
	// blocks, try_table, and on_clauses) is pre-parsed once at Compile time.
	astMod, err := wasm.DecodeModuleWithFeatures(wasmBytes, wasm.ValidationFeatures{
		CompactImports:       cfg.features.IsEnabled(CoreFeatureCompactImports),
		MultiMemory:          cfg.features.IsEnabled(CoreFeatureMultiMemory),
		ExtendedConstGlobals: cfg.features.IsEnabled(CoreFeatureExtendedConstExpressions),
		StackSwitching:       cfg.features.IsEnabled(CoreFeatureStackSwitching),
	})
	if err != nil {
		return nil, wrapContextError("decode", err)
	}
	ssm := &stackSwitchingModule{
		mod:     astMod,
		exports: make(map[string]wasm.Export, len(astMod.Exports)),
	}
	for i := range astMod.Types {
		ssm.flatTypes = append(ssm.flatTypes, astMod.Types[i].SubTypes...)
	}
	for _, imp := range astMod.Imports {
		switch imp.Type.Kind {
		case wasm.ExternFunc:
			ssm.funcTypes = append(ssm.funcTypes, imp.Type.FuncType().Index)
		case wasm.ExternTag:
			ssm.tagTypes = append(ssm.tagTypes, imp.Type.TagType().Type.Index)
		}
	}
	for _, ft := range astMod.FuncTypes {
		ssm.funcTypes = append(ssm.funcTypes, ft.Index)
	}
	for _, tg := range astMod.Tags {
		ssm.tagTypes = append(ssm.tagTypes, tg.Type.Index)
	}
	ssm.funcBody = make([][]wasm.Instruction, len(astMod.Code))
	for i := range astMod.Code {
		if len(astMod.Code[i].Body.Instrs) > 0 {
			ssm.funcBody[i] = astMod.Code[i].Body.Instrs
		} else if len(astMod.Code[i].BodyBytes) > 0 {
			expr, err := wasm.DecodeExprBytes(astMod.Code[i].BodyBytes)
			if err != nil {
				return nil, wrapContextError("decode", err)
			}
			ssm.funcBody[i] = expr.Instrs
		}
	}

	c := &Compiled{
		Exports:        make(map[string]int, len(astMod.Exports)),
		Funcs:          make([]FuncSig, len(ssm.funcTypes)),
		Entry:          make([]int, len(ssm.funcTypes)),
		stackSwitching: ssm,
		boundsMode:     cfg.boundsChecks,
	}
	for i, tidx := range ssm.funcTypes {
		if int(tidx) < len(ssm.flatTypes) && ssm.flatTypes[tidx].Comp.Kind == wasm.CompFunc {
			ft := ssm.flatTypes[tidx].Comp
			c.Funcs[i] = FuncSig{
				Params:  ssValTypesToAPI(ft.Params),
				Results: ssValTypesToAPI(ft.Results),
			}
		}
	}
	if len(astMod.Memories) > 0 {
		c.HasMemory = true
		c.MemMinPages = uint32(astMod.Memories[0].Limits.Min)
		if astMod.Memories[0].Limits.HasMax {
			c.MemHasMax = true
			c.MemMaxPages = uint32(astMod.Memories[0].Limits.Max)
		}
	}
	for _, exp := range astMod.Exports {
		ssm.exports[exp.Name] = exp
		if exp.Index.Kind == wasm.ExternFunc {
			c.Exports[exp.Name] = int(exp.Index.Index)
		}
	}
	if astMod.Start != nil {
		c.HasStart = true
		c.StartLocalFunc = int(*astMod.Start)
	}
	return c, nil
}

// --- Pooled lightweight continuation fibers ---

type contResumeKind uint8

const (
	contResumeValues contResumeKind = iota
	contResumeThrow
	contResumeAbort
)

type contResumeMsg struct {
	kind   contResumeKind
	values []uint64
	exn    *ssException
}

type contYieldKind uint8

const (
	contYieldReturn contYieldKind = iota
	contYieldSuspend
	contYieldSwitch
	contYieldException
	contYieldTrap
)

type contYieldMsg struct {
	kind       contYieldKind
	tagIdx     uint32
	targetCont uint32
	values     []uint64
	exn        *ssException
	err        error
}

type contWorkerJob struct {
	inst    *stackSwitchingInstance
	cont    *ssContinuation
	funcIdx uint32
	args    []uint64
}

type contWorker struct {
	jobCh chan contWorkerJob
}

var contWorkerMu sync.Mutex
var contWorkerFree []*contWorker

func acquireContWorker() *contWorker {
	contWorkerMu.Lock()
	if n := len(contWorkerFree); n > 0 {
		w := contWorkerFree[n-1]
		contWorkerFree[n-1] = nil
		contWorkerFree = contWorkerFree[:n-1]
		contWorkerMu.Unlock()
		return w
	}
	contWorkerMu.Unlock()
	w := &contWorker{jobCh: make(chan contWorkerJob, 1)}
	go w.loop()
	return w
}

func (w *contWorker) loop() {
	for job := range w.jobCh {
		job.inst.runContinuationFiber(job.cont, job.funcIdx, job.args)
		// Return worker to free list immediately after continuation finishes.
		contWorkerMu.Lock()
		if len(contWorkerFree) < 16 {
			contWorkerFree = append(contWorkerFree, w)
		}
		contWorkerMu.Unlock()
	}
}

type ssContinuation struct {
	id          uint32
	funcIdx     uint32
	contTypeIdx uint32
	boundArgs   []uint64
	started     bool
	consumed    atomic.Bool
	resumeCh    chan contResumeMsg
	yieldCh     chan contYieldMsg
}

type ssException struct {
	tagIdx uint32
	values []uint64
}

func (e *ssException) Error() string {
	return fmt.Sprintf("wasm exception: tag %d", e.tagIdx)
}

type ssBranch struct {
	depth  uint32
	values []uint64
}

type ssReturn struct {
	values []uint64
}

type ssTailCall struct {
	funcIdx uint32
	args    []uint64
}

type ssMemory struct {
	data   []byte
	max    uint64
	hasMax bool
}

type stackSwitchingInstance struct {
	mod       *stackSwitchingModule
	globals   []uint64
	tables    [][]uint64
	memories  []*ssMemory
	hostFuncs map[uint32]any

	contMu   sync.Mutex
	nextCont uint32
	conts    map[uint32]*ssContinuation

	exnMu   sync.Mutex
	nextExn uint32
	exns    map[uint32]*ssException
}

func (ssm *stackSwitchingModule) instantiate(imports resolvedImports) (*stackSwitchingInstance, error) {
	in := &stackSwitchingInstance{
		mod:       ssm,
		hostFuncs: make(map[uint32]any),
		nextCont:  1,
		conts:     make(map[uint32]*ssContinuation, 16),
		nextExn:   1,
		exns:      make(map[uint32]*ssException, 8),
	}
	m := ssm.mod

	// Resolve imports.
	var funcIdx uint32
	for _, imp := range m.Imports {
		key := imp.Module + "\x00" + imp.Name
		switch imp.Type.Kind {
		case wasm.ExternFunc:
			funcIdx++
		case wasm.ExternMem:
			if mem, ok := imports.memory(key); ok {
				in.memories = append(in.memories, &ssMemory{data: mem.UnsafeBytes()})
			} else {
				mt := imp.Type.MemType()
				in.memories = append(in.memories, &ssMemory{
					data:   make([]byte, mt.Limits.Min*65536),
					max:    mt.Limits.Max,
					hasMax: mt.Limits.HasMax,
				})
			}
		case wasm.ExternGlobal:
			in.globals = append(in.globals, 0)
		case wasm.ExternTable:
			tt := imp.Type.TableType()
			in.tables = append(in.tables, make([]uint64, tt.Limits.Min))
		}
	}
	_ = funcIdx

	// Local memories.
	for _, mt := range m.Memories {
		in.memories = append(in.memories, &ssMemory{
			data:   make([]byte, mt.Limits.Min*65536),
			max:    mt.Limits.Max,
			hasMax: mt.Limits.HasMax,
		})
	}
	// Local tables.
	for _, tt := range m.Tables {
		in.tables = append(in.tables, make([]uint64, tt.Type.Limits.Min))
	}
	// Local globals.
	for _, g := range m.Globals {
		v, err := in.evalConstExpr(g.Init)
		if err != nil {
			return nil, err
		}
		in.globals = append(in.globals, v)
	}
	// Active element segments.
	for _, el := range m.Elements {
		if el.Mode.Kind != wasm.ElemActive {
			continue
		}
		off, err := in.evalConstExpr(el.Mode.Offset)
		if err != nil {
			return nil, err
		}
		tbl := in.tables[el.Mode.Table]
		if el.Kind.Kind == wasm.ElemFuncs {
			for i, fidx := range el.Kind.Funcs {
				if int(off)+i < len(tbl) {
					tbl[int(off)+i] = uint64(fidx) + 1 // 1-based non-null funcref
				}
			}
		} else {
			for i, expr := range el.Kind.Exprs {
				v, err := in.evalConstExpr(expr)
				if err != nil {
					return nil, err
				}
				if int(off)+i < len(tbl) {
					tbl[int(off)+i] = v
				}
			}
		}
	}
	// Active data segments.
	for i := 0; i < m.NumDataSegments(); i++ {
		d := m.DataSegment(i)
		if d.Mode.Kind != wasm.DataActive {
			continue
		}
		off, err := in.evalConstExpr(d.Mode.Offset)
		if err != nil {
			return nil, err
		}
		mem := in.memories[d.Mode.Mem]
		if off+uint64(len(d.Init)) > uint64(len(mem.data)) {
			return nil, errors.New("wasm trap: out of bounds memory access")
		}
		copy(mem.data[off:], d.Init)
	}
	if m.Start != nil {
		if _, err := in.callFunc(nil, uint32(*m.Start), nil); err != nil {
			return nil, err
		}
	}
	return in, nil
}

func (in *stackSwitchingInstance) close() {
	in.contMu.Lock()
	conts := make([]*ssContinuation, 0, len(in.conts))
	for _, c := range in.conts {
		conts = append(conts, c)
	}
	in.conts = nil
	in.contMu.Unlock()
	for _, c := range conts {
		if c.started && c.consumed.CompareAndSwap(false, true) {
			select {
			case c.resumeCh <- contResumeMsg{kind: contResumeAbort}:
			default:
			}
		}
	}
}

func (in *stackSwitchingInstance) evalConstExpr(expr wasm.Expr) (uint64, error) {
	instrs := expr.Instrs
	if len(instrs) == 0 && len(expr.BodyBytes) > 0 {
		decoded, err := wasm.DecodeExprBytes(expr.BodyBytes)
		if err != nil {
			return 0, err
		}
		instrs = decoded.Instrs
	}
	var v uint64
	for _, instr := range instrs {
		switch instr.Kind {
		case wasm.InstrI32Const:
			v = uint64(uint32(instr.I32))
		case wasm.InstrI64Const:
			v = uint64(instr.I64)
		case wasm.InstrF32Const:
			v = uint64(instr.F32Bits)
		case wasm.InstrF64Const:
			v = instr.F64Bits
		case wasm.InstrRefNull:
			v = 0
		case wasm.InstrRefFunc:
			v = uint64(instr.Index) + 1 // 1-based non-null funcref handle
		case wasm.InstrGlobalGet:
			v = in.globals[instr.Index]
		}
	}
	return v, nil
}

func (in *stackSwitchingInstance) allocCont(funcIdx, contTypeIdx uint32, boundArgs []uint64) (uint32, error) {
	in.contMu.Lock()
	if in.conts == nil {
		in.contMu.Unlock()
		return 0, errors.New("wago: instance is closed")
	}
	id := in.nextCont
	in.nextCont++
	c := &ssContinuation{
		id:          id,
		funcIdx:     funcIdx,
		contTypeIdx: contTypeIdx,
		boundArgs:   boundArgs,
		resumeCh:    make(chan contResumeMsg, 1),
		yieldCh:     make(chan contYieldMsg, 1),
	}
	in.conts[id] = c
	in.contMu.Unlock()
	return id, nil
}

func (in *stackSwitchingInstance) rewrapCont(existing *ssContinuation, newTypeIdx uint32, newBoundArgs []uint64) (uint32, error) {
	in.contMu.Lock()
	if in.conts == nil {
		in.contMu.Unlock()
		return 0, errors.New("wago: instance is closed")
	}
	id := in.nextCont
	in.nextCont++
	var bound []uint64
	if len(existing.boundArgs) > 0 || len(newBoundArgs) > 0 {
		bound = make([]uint64, 0, len(existing.boundArgs)+len(newBoundArgs))
		bound = append(bound, existing.boundArgs...)
		bound = append(bound, newBoundArgs...)
	}
	c := &ssContinuation{
		id:          id,
		funcIdx:     existing.funcIdx,
		contTypeIdx: newTypeIdx,
		boundArgs:   bound,
		started:     existing.started,
		resumeCh:    existing.resumeCh,
		yieldCh:     existing.yieldCh,
	}
	in.conts[id] = c
	in.contMu.Unlock()
	return id, nil
}

func (in *stackSwitchingInstance) consumeCont(handle uint32) (*ssContinuation, error) {
	if handle == 0 {
		return nil, errors.New("wasm trap: null continuation reference")
	}
	in.contMu.Lock()
	c := in.conts[handle]
	if c != nil {
		delete(in.conts, handle)
	}
	in.contMu.Unlock()
	if c == nil || !c.consumed.CompareAndSwap(false, true) {
		return nil, errors.New("wasm trap: continuation already consumed")
	}
	return c, nil
}

func (in *stackSwitchingInstance) invoke(ctx context.Context, name string, args []uint64) ([]uint64, error) {
	in.contMu.Lock()
	closed := in.conts == nil
	in.contMu.Unlock()
	if closed {
		return nil, errors.New("wago: instance is closed")
	}
	exp, ok := in.mod.exports[name]
	if !ok || exp.Index.Kind != wasm.ExternFunc {
		return nil, fmt.Errorf("wago: export %q not found", name)
	}
	ft := in.funcSig(exp.Index.Index)
	if len(args) != len(ft.Params) {
		return nil, fmt.Errorf("wago: export %q expects %d argument(s), got %d", name, len(ft.Params), len(args))
	}
	return in.callFunc(nil, exp.Index.Index, args)
}

func (in *stackSwitchingInstance) runContinuationFiber(cont *ssContinuation, funcIdx uint32, args []uint64) {
	res, err := in.callFunc(cont, funcIdx, args)
	if err != nil {
		if exn, ok := err.(*ssException); ok {
			cont.yieldCh <- contYieldMsg{kind: contYieldException, exn: exn}
			return
		}
		if errors.Is(err, errContAborted) {
			return
		}
		cont.yieldCh <- contYieldMsg{kind: contYieldTrap, err: err}
		return
	}
	cont.yieldCh <- contYieldMsg{kind: contYieldReturn, values: res}
}

var errContAborted = errors.New("continuation aborted")

func (in *stackSwitchingInstance) funcSig(funcIdx uint32) *wasm.CompType {
	tidx := in.mod.funcTypes[funcIdx]
	return &in.mod.flatTypes[tidx].Comp
}

func (in *stackSwitchingInstance) contFuncSig(contTypeIdx uint32) *wasm.CompType {
	ct := &in.mod.flatTypes[contTypeIdx].Comp
	return &in.mod.flatTypes[ct.ContFunc].Comp
}

func (in *stackSwitchingInstance) tagSig(tagIdx uint32) *wasm.CompType {
	tidx := in.mod.tagTypes[tagIdx]
	return &in.mod.flatTypes[tidx].Comp
}

func (in *stackSwitchingInstance) blockArity(bt wasm.BlockType) (params, results int) {
	switch bt.Kind {
	case wasm.BlockVoid:
		return 0, 0
	case wasm.BlockVal:
		return 0, 1
	case wasm.BlockTypeIndex:
		ft := &in.mod.flatTypes[bt.Type.Index].Comp
		return len(ft.Params), len(ft.Results)
	}
	return 0, 0
}

func (in *stackSwitchingInstance) callFunc(fiber *ssContinuation, funcIdx uint32, args []uint64) ([]uint64, error) {
	for {
		importCount := uint32(0)
		for _, imp := range in.mod.mod.Imports {
			if imp.Type.Kind == wasm.ExternFunc {
				importCount++
			}
		}
		if funcIdx < importCount {
			return nil, fmt.Errorf("wago: imported function %d not bound", funcIdx)
		}
		localIdx := funcIdx - importCount
		fn := &in.mod.mod.Code[localIdx]
		ft := in.funcSig(funcIdx)
		totalLocals := len(ft.Params)
		for _, ld := range fn.Locals.Runs {
			totalLocals += int(ld.Count)
		}
		locals := make([]uint64, totalLocals)
		copy(locals, args)
		var stack []uint64
		br, ret, tail, exn, err := in.execInstrs(fiber, in.mod.funcBody[localIdx], locals, &stack, []int{len(ft.Results)})
		if err != nil {
			return nil, err
		}
		if exn != nil {
			return nil, exn
		}
		if tail != nil {
			funcIdx = tail.funcIdx
			args = tail.args
			continue
		}
		if ret != nil {
			return ret.values, nil
		}
		if br != nil {
			return br.values, nil
		}
		nRes := len(ft.Results)
		if len(stack) < nRes {
			return nil, errors.New("wasm trap: stack underflow")
		}
		out := make([]uint64, nRes)
		copy(out, stack[len(stack)-nRes:])
		return out, nil
	}
}

func (in *stackSwitchingInstance) resumeLoop(
	fiber *ssContinuation,
	cont *ssContinuation,
	initMsg contResumeMsg,
	initArgs []uint64,
	clauses []wasm.OnClause,
) (handlerLabel int, handlerVals []uint64, retVals []uint64, exn *ssException, err error) {
	cur := cont
	msg := initMsg
	args := initArgs

	for {
		if !cur.started {
			cur.started = true
			bound := cur.boundArgs
			cur.boundArgs = nil
			if msg.kind == contResumeThrow {
				// Per spec, resume_throw on an unstarted continuation throws
				// immediately before entering its function body.
				return -1, nil, nil, msg.exn, nil
			}
			fullArgs := args
			if len(bound) > 0 {
				fullArgs = make([]uint64, 0, len(bound)+len(args))
				fullArgs = append(fullArgs, bound...)
				fullArgs = append(fullArgs, args...)
			}
			w := acquireContWorker()
			w.jobCh <- contWorkerJob{inst: in, cont: cur, funcIdx: cur.funcIdx, args: fullArgs}
		} else {
			bound := cur.boundArgs
			cur.boundArgs = nil
			if msg.kind == contResumeValues && len(bound) > 0 {
				fullVals := make([]uint64, 0, len(bound)+len(msg.values))
				fullVals = append(fullVals, bound...)
				fullVals = append(fullVals, msg.values...)
				msg = contResumeMsg{kind: contResumeValues, values: fullVals}
			}
			cur.resumeCh <- msg
		}

		yield := <-cur.yieldCh
		switch yield.kind {
		case contYieldReturn:
			return -1, nil, yield.values, nil, nil
		case contYieldTrap:
			return -1, nil, nil, nil, yield.err
		case contYieldException:
			return -1, nil, nil, yield.exn, nil

		case contYieldSuspend:
			// Check on $tag $label handlers in order.
			matched := false
			for _, cl := range clauses {
				if cl.Kind == wasm.OnLabel && cl.Tag == yield.tagIdx {
					// Create a fresh single-shot handle for the suspended continuation.
					newHandle, rErr := in.rewrapCont(cur, cur.contTypeIdx, nil)
					if rErr != nil {
						cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
						return -1, nil, nil, nil, rErr
					}
					vals := make([]uint64, len(yield.values)+1)
					copy(vals, yield.values)
					vals[len(yield.values)] = uint64(newHandle)
					return int(cl.Label), vals, nil, nil, nil
				}
			}
			if !matched {
				if fiber == nil {
					// Abort the suspended worker cleanly before returning trap.
					cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
					return -1, nil, nil, nil, errors.New("wasm trap: unhandled suspend")
				}
				// Forward suspend up to outer resume!
				fiber.yieldCh <- contYieldMsg{kind: contYieldSuspend, tagIdx: yield.tagIdx, values: yield.values}
				outerMsg := <-fiber.resumeCh
				if outerMsg.kind == contResumeAbort {
					cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
					return -1, nil, nil, nil, errContAborted
				}
				msg = outerMsg
				continue
			}

		case contYieldSwitch:
			// Check on $tag switch handlers.
			matched := false
			for _, cl := range clauses {
				if cl.Kind == wasm.OnSwitch && cl.Tag == yield.tagIdx {
					matched = true
					break
				}
			}
			if matched {
				targetCont, cErr := in.consumeCont(yield.targetCont)
				if cErr != nil {
					cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
					return -1, nil, nil, nil, cErr
				}
				// Wrap current suspended continuation as last arg to targetCont.
				retContHandle, rErr := in.rewrapCont(cur, cur.contTypeIdx, nil)
				if rErr != nil {
					cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
					if targetCont.started {
						targetCont.resumeCh <- contResumeMsg{kind: contResumeAbort}
					}
					return -1, nil, nil, nil, rErr
				}
				nextArgs := make([]uint64, len(yield.values)+1)
				copy(nextArgs, yield.values)
				nextArgs[len(yield.values)] = uint64(retContHandle)
				cur = targetCont
				args = nextArgs
				msg = contResumeMsg{kind: contResumeValues, values: nextArgs}
				continue
			}
			if fiber == nil {
				cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
				return -1, nil, nil, nil, errors.New("wasm trap: unhandled suspend")
			}
			fiber.yieldCh <- yield
			outerMsg := <-fiber.resumeCh
			if outerMsg.kind == contResumeAbort {
				cur.resumeCh <- contResumeMsg{kind: contResumeAbort}
				return -1, nil, nil, nil, errContAborted
			}
			msg = outerMsg
		}
	}
}

func ssFuncTypesEqual(a, b *wasm.CompType) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || a.Kind != wasm.CompFunc || b.Kind != wasm.CompFunc {
		return false
	}
	if len(a.Params) != len(b.Params) || len(a.Results) != len(b.Results) {
		return false
	}
	for i := range a.Params {
		if a.Params[i] != b.Params[i] {
			return false
		}
	}
	for i := range a.Results {
		if a.Results[i] != b.Results[i] {
			return false
		}
	}
	return true
}

func (in *stackSwitchingInstance) execInstrs(
	fiber *ssContinuation,
	instrs []wasm.Instruction,
	locals []uint64,
	stack *[]uint64,
	labelArities []int,
) (*ssBranch, *ssReturn, *ssTailCall, *ssException, error) {
	pop := func() uint64 {
		s := *stack
		v := s[len(s)-1]
		*stack = s[:len(s)-1]
		return v
	}
	popN := func(n int) []uint64 {
		if n == 0 {
			return nil
		}
		s := *stack
		out := make([]uint64, n)
		copy(out, s[len(s)-n:])
		*stack = s[:len(s)-n]
		return out
	}
	push := func(v uint64) {
		*stack = append(*stack, v)
	}
	pushAll := func(vals []uint64) {
		*stack = append(*stack, vals...)
	}
	branchValues := func(depth uint32) ([]uint64, error) {
		idx := len(labelArities) - 1 - int(depth)
		if idx < 0 || idx >= len(labelArities) {
			return nil, errors.New("wasm trap: invalid branch depth")
		}
		arity := labelArities[idx]
		if len(*stack) < arity {
			return nil, errors.New("wasm trap: stack underflow")
		}
		if arity == 0 {
			return nil, nil
		}
		vals := make([]uint64, arity)
		copy(vals, (*stack)[len(*stack)-arity:])
		return vals, nil
	}

	for idx := range instrs {
		instr := &instrs[idx]
		switch instr.Kind {
		case wasm.InstrUnreachable:
			return nil, nil, nil, nil, errors.New("wasm trap: unreachable")
		case wasm.InstrNop:

		case wasm.InstrBlock:
			p, r := in.blockArity(instr.BlockType())
			if len(*stack) < p {
				return nil, nil, nil, nil, errors.New("wasm trap: stack underflow")
			}
			base := len(*stack) - p
			br, ret, tail, exn, err := in.execInstrs(fiber, instr.Body().Instrs, locals, stack, append(labelArities, r))
			if err != nil || exn != nil || ret != nil || tail != nil {
				return nil, ret, tail, exn, err
			}
			if br != nil {
				*stack = (*stack)[:base]
				if br.depth == 0 {
					pushAll(br.values)
				} else {
					br.depth--
					return br, nil, nil, nil, nil
				}
			} else {
				if r > 0 {
					copy((*stack)[base:], (*stack)[len(*stack)-r:])
				}
				*stack = (*stack)[:base+r]
			}

		case wasm.InstrLoop:
			p, r := in.blockArity(instr.BlockType())
			if len(*stack) < p {
				return nil, nil, nil, nil, errors.New("wasm trap: stack underflow")
			}
			base := len(*stack) - p
			loopLabels := append(labelArities, p)
			for {
				br, ret, tail, exn, err := in.execInstrs(fiber, instr.Body().Instrs, locals, stack, loopLabels)
				if err != nil || exn != nil || ret != nil || tail != nil {
					return nil, ret, tail, exn, err
				}
				if br != nil {
					*stack = (*stack)[:base]
					if br.depth == 0 {
						pushAll(br.values)
						continue
					}
					br.depth--
					return br, nil, nil, nil, nil
				}
				if r > 0 {
					copy((*stack)[base:], (*stack)[len(*stack)-r:])
				}
				*stack = (*stack)[:base+r]
				break
			}

		case wasm.InstrIf:
			cond := uint32(pop())
			p, r := in.blockArity(instr.BlockType())
			if len(*stack) < p {
				return nil, nil, nil, nil, errors.New("wasm trap: stack underflow")
			}
			base := len(*stack) - p
			body := instr.Else()
			if cond != 0 {
				body = instr.Then()
			}
			br, ret, tail, exn, err := in.execInstrs(fiber, body, locals, stack, append(labelArities, r))
			if err != nil || exn != nil || ret != nil || tail != nil {
				return nil, ret, tail, exn, err
			}
			if br != nil {
				*stack = (*stack)[:base]
				if br.depth == 0 {
					pushAll(br.values)
				} else {
					br.depth--
					return br, nil, nil, nil, nil
				}
			} else {
				if r > 0 {
					copy((*stack)[base:], (*stack)[len(*stack)-r:])
				}
				*stack = (*stack)[:base+r]
			}

		case wasm.InstrTryTable:
			p, r := in.blockArity(instr.BlockType())
			if len(*stack) < p {
				return nil, nil, nil, nil, errors.New("wasm trap: stack underflow")
			}
			base := len(*stack) - p
			br, ret, tail, exn, err := in.execInstrs(fiber, instr.Body().Instrs, locals, stack, append(labelArities, r))
			if err != nil || ret != nil || tail != nil {
				return nil, ret, tail, nil, err
			}
			if exn != nil {
				*stack = (*stack)[:base]
				for _, c := range instr.Catches() {
					switch c.Kind {
					case wasm.CatchTag:
						if uint32(c.Tag) == exn.tagIdx {
							return &ssBranch{depth: uint32(c.Label), values: exn.values}, nil, nil, nil, nil
						}
					case wasm.CatchRef:
						if uint32(c.Tag) == exn.tagIdx {
							in.exnMu.Lock()
							eid := in.nextExn
							in.nextExn++
							in.exns[eid] = exn
							in.exnMu.Unlock()
							vals := append(append([]uint64(nil), exn.values...), uint64(eid))
							return &ssBranch{depth: uint32(c.Label), values: vals}, nil, nil, nil, nil
						}
					case wasm.CatchAll:
						return &ssBranch{depth: uint32(c.Label)}, nil, nil, nil, nil
					case wasm.CatchAllRef:
						in.exnMu.Lock()
						eid := in.nextExn
						in.nextExn++
						in.exns[eid] = exn
						in.exnMu.Unlock()
						return &ssBranch{depth: uint32(c.Label), values: []uint64{uint64(eid)}}, nil, nil, nil, nil
					}
				}
				return nil, nil, nil, exn, nil
			} else if br != nil {
				*stack = (*stack)[:base]
				if br.depth == 0 {
					pushAll(br.values)
				} else {
					br.depth--
					return br, nil, nil, nil, nil
				}
			} else {
				if r > 0 {
					copy((*stack)[base:], (*stack)[len(*stack)-r:])
				}
				*stack = (*stack)[:base+r]
			}

		case wasm.InstrThrow:
			tagFT := in.tagSig(instr.Index)
			vals := popN(len(tagFT.Params))
			return nil, nil, nil, &ssException{tagIdx: instr.Index, values: vals}, nil

		case wasm.InstrThrowRef:
			eid := uint32(pop())
			if eid == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: null exception reference")
			}
			in.exnMu.Lock()
			exn := in.exns[eid]
			in.exnMu.Unlock()
			if exn == nil {
				return nil, nil, nil, nil, errors.New("wasm trap: null exception reference")
			}
			return nil, nil, nil, exn, nil

		case wasm.InstrBr:
			vals, err := branchValues(instr.Index)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			return &ssBranch{depth: instr.Index, values: vals}, nil, nil, nil, nil

		case wasm.InstrBrIf:
			if uint32(pop()) != 0 {
				vals, err := branchValues(instr.Index)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				return &ssBranch{depth: instr.Index, values: vals}, nil, nil, nil, nil
			}

		case wasm.InstrBrTable:
			i := uint32(pop())
			labels := instr.Indices()
			target := instr.Index
			if int(i) < len(labels) {
				target = labels[i]
			}
			vals, err := branchValues(target)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			return &ssBranch{depth: target, values: vals}, nil, nil, nil, nil

		case wasm.InstrReturn:
			arity := labelArities[0]
			if len(*stack) < arity {
				return nil, nil, nil, nil, errors.New("wasm trap: stack underflow")
			}
			var vals []uint64
			if arity > 0 {
				vals = make([]uint64, arity)
				copy(vals, (*stack)[len(*stack)-arity:])
			}
			return nil, &ssReturn{values: vals}, nil, nil, nil

		case wasm.InstrCall:
			ft := in.funcSig(instr.Index)
			args := popN(len(ft.Params))
			res, err := in.callFunc(fiber, instr.Index, args)
			if err != nil {
				if exn, ok := err.(*ssException); ok {
					return nil, nil, nil, exn, nil
				}
				return nil, nil, nil, nil, err
			}
			pushAll(res)

		case wasm.InstrReturnCall:
			ft := in.funcSig(instr.Index)
			args := popN(len(ft.Params))
			return nil, nil, &ssTailCall{funcIdx: instr.Index, args: args}, nil, nil

		case wasm.InstrCallIndirect:
			elemIdx := uint32(pop())
			tbl := in.tables[instr.Index2]
			if int(elemIdx) >= len(tbl) {
				return nil, nil, nil, nil, errors.New("wasm trap: undefined element")
			}
			fref := tbl[elemIdx]
			if fref == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: uninitialized element")
			}
			fidx := uint32(fref - 1)
			if int(fidx) >= len(in.mod.funcTypes) {
				return nil, nil, nil, nil, errors.New("wasm trap: indirect call type mismatch")
			}
			ft := &in.mod.flatTypes[instr.Index].Comp
			if in.mod.funcTypes[fidx] != instr.Index && !ssFuncTypesEqual(in.funcSig(fidx), ft) {
				return nil, nil, nil, nil, errors.New("wasm trap: indirect call type mismatch")
			}
			args := popN(len(ft.Params))
			res, err := in.callFunc(fiber, fidx, args)
			if err != nil {
				if exn, ok := err.(*ssException); ok {
					return nil, nil, nil, exn, nil
				}
				return nil, nil, nil, nil, err
			}
			pushAll(res)

		case wasm.InstrCallRef:
			fref := pop()
			if fref == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: null function reference")
			}
			fidx := uint32(fref - 1)
			ft := &in.mod.flatTypes[instr.Index].Comp
			args := popN(len(ft.Params))
			res, err := in.callFunc(fiber, fidx, args)
			if err != nil {
				if exn, ok := err.(*ssException); ok {
					return nil, nil, nil, exn, nil
				}
				return nil, nil, nil, nil, err
			}
			pushAll(res)

		// --- Stack Switching instructions ---
		case wasm.InstrContNew:
			fref := pop()
			if fref == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: null function reference")
			}
			handle, err := in.allocCont(uint32(fref-1), instr.Index, nil)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			push(uint64(handle))

		case wasm.InstrContBind:
			ft1 := in.contFuncSig(instr.Index)
			ft2 := in.contFuncSig(instr.Index2)
			boundCount := len(ft1.Params) - len(ft2.Params)
			contHandle := uint32(pop())
			boundArgs := popN(boundCount)
			src, err := in.consumeCont(contHandle)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			dstHandle, err := in.rewrapCont(src, instr.Index2, boundArgs)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			push(uint64(dstHandle))

		case wasm.InstrSuspend:
			tagFT := in.tagSig(instr.Index)
			args := popN(len(tagFT.Params))
			if fiber == nil {
				return nil, nil, nil, nil, errors.New("wasm trap: unhandled suspend")
			}
			fiber.yieldCh <- contYieldMsg{kind: contYieldSuspend, tagIdx: instr.Index, values: args}
			msg := <-fiber.resumeCh
			switch msg.kind {
			case contResumeAbort:
				return nil, nil, nil, nil, errContAborted
			case contResumeThrow:
				return nil, nil, nil, msg.exn, nil
			case contResumeValues:
				pushAll(msg.values)
			}

		case wasm.InstrResume:
			ft := in.contFuncSig(instr.Index)
			contHandle := uint32(pop())
			args := popN(len(ft.Params))
			cont, err := in.consumeCont(contHandle)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			label, hVals, retVals, exn, err := in.resumeLoop(fiber, cont, contResumeMsg{kind: contResumeValues, values: args}, args, instr.OnClauses())
			if err != nil || exn != nil {
				return nil, nil, nil, exn, err
			}
			if label >= 0 {
				return &ssBranch{depth: uint32(label), values: hVals}, nil, nil, nil, nil
			}
			pushAll(retVals)

		case wasm.InstrResumeThrow:
			exnFT := in.tagSig(instr.Index2)
			contHandle := uint32(pop())
			exnVals := popN(len(exnFT.Params))
			cont, err := in.consumeCont(contHandle)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			exnObj := &ssException{tagIdx: instr.Index2, values: exnVals}
			label, hVals, retVals, exn, err := in.resumeLoop(fiber, cont, contResumeMsg{kind: contResumeThrow, exn: exnObj}, nil, instr.OnClauses())
			if err != nil || exn != nil {
				return nil, nil, nil, exn, err
			}
			if label >= 0 {
				return &ssBranch{depth: uint32(label), values: hVals}, nil, nil, nil, nil
			}
			pushAll(retVals)

		case wasm.InstrResumeThrowRef:
			contHandle := uint32(pop())
			eid := uint32(pop())
			if eid == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: null exception reference")
			}
			in.exnMu.Lock()
			exnObj := in.exns[eid]
			in.exnMu.Unlock()
			if exnObj == nil {
				return nil, nil, nil, nil, errors.New("wasm trap: null exception reference")
			}
			cont, err := in.consumeCont(contHandle)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			label, hVals, retVals, exn, err := in.resumeLoop(fiber, cont, contResumeMsg{kind: contResumeThrow, exn: exnObj}, nil, instr.OnClauses())
			if err != nil || exn != nil {
				return nil, nil, nil, exn, err
			}
			if label >= 0 {
				return &ssBranch{depth: uint32(label), values: hVals}, nil, nil, nil, nil
			}
			pushAll(retVals)

		case wasm.InstrSwitch:
			targetFT := in.contFuncSig(instr.Index)
			targetHandle := uint32(pop())
			args := popN(len(targetFT.Params) - 1)
			if fiber == nil {
				return nil, nil, nil, nil, errors.New("wasm trap: unhandled suspend")
			}
			fiber.yieldCh <- contYieldMsg{
				kind:       contYieldSwitch,
				tagIdx:     instr.Index2,
				targetCont: targetHandle,
				values:     args,
			}
			msg := <-fiber.resumeCh
			switch msg.kind {
			case contResumeAbort:
				return nil, nil, nil, nil, errContAborted
			case contResumeThrow:
				return nil, nil, nil, msg.exn, nil
			case contResumeValues:
				pushAll(msg.values)
			}

		// --- Parametric, Variables, Tables, References ---
		case wasm.InstrDrop:
			pop()
		case wasm.InstrSelect:
			c := uint32(pop())
			v2 := pop()
			v1 := pop()
			if c != 0 {
				push(v1)
			} else {
				push(v2)
			}
		case wasm.InstrLocalGet:
			push(locals[instr.Index])
		case wasm.InstrLocalSet:
			locals[instr.Index] = pop()
		case wasm.InstrLocalTee:
			v := (*stack)[len(*stack)-1]
			locals[instr.Index] = v
		case wasm.InstrGlobalGet:
			push(in.globals[instr.Index])
		case wasm.InstrGlobalSet:
			in.globals[instr.Index] = pop()
		case wasm.InstrTableGet:
			i := uint32(pop())
			tbl := in.tables[instr.Index]
			if int(i) >= len(tbl) {
				return nil, nil, nil, nil, errors.New("wasm trap: out of bounds table access")
			}
			push(tbl[i])
		case wasm.InstrTableSet:
			v := pop()
			i := uint32(pop())
			tbl := in.tables[instr.Index]
			if int(i) >= len(tbl) {
				return nil, nil, nil, nil, errors.New("wasm trap: out of bounds table access")
			}
			tbl[i] = v
		case wasm.InstrRefNull:
			push(0)
		case wasm.InstrRefIsNull:
			if pop() == 0 {
				push(1)
			} else {
				push(0)
			}
		case wasm.InstrRefFunc:
			push(uint64(instr.Index) + 1)
		case wasm.InstrRefAsNonNull:
			v := pop()
			if v == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: null reference")
			}
			push(v)
		case wasm.InstrBrOnNull:
			v := pop()
			if v == 0 {
				vals, err := branchValues(instr.Index)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				return &ssBranch{depth: instr.Index, values: vals}, nil, nil, nil, nil
			}
			push(v)
		case wasm.InstrBrOnNonNull:
			v := pop()
			if v != 0 {
				push(v)
				vals, err := branchValues(instr.Index)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				return &ssBranch{depth: instr.Index, values: vals}, nil, nil, nil, nil
			}

		// --- Memory ---
		case wasm.InstrI32Load:
			ma := instr.MemArg()
			addr := uint64(uint32(pop())) + ma.Offset
			mem := in.memories[memArgIndex(ma)]
			if addr+4 > uint64(len(mem.data)) {
				return nil, nil, nil, nil, errors.New("wasm trap: out of bounds memory access")
			}
			push(uint64(binary.LittleEndian.Uint32(mem.data[addr:])))
		case wasm.InstrI64Load:
			ma := instr.MemArg()
			addr := uint64(uint32(pop())) + ma.Offset
			mem := in.memories[memArgIndex(ma)]
			if addr+8 > uint64(len(mem.data)) {
				return nil, nil, nil, nil, errors.New("wasm trap: out of bounds memory access")
			}
			push(binary.LittleEndian.Uint64(mem.data[addr:]))
		case wasm.InstrI32Store:
			val := uint32(pop())
			ma := instr.MemArg()
			addr := uint64(uint32(pop())) + ma.Offset
			mem := in.memories[memArgIndex(ma)]
			if addr+4 > uint64(len(mem.data)) {
				return nil, nil, nil, nil, errors.New("wasm trap: out of bounds memory access")
			}
			binary.LittleEndian.PutUint32(mem.data[addr:], val)
		case wasm.InstrI64Store:
			val := pop()
			ma := instr.MemArg()
			addr := uint64(uint32(pop())) + ma.Offset
			mem := in.memories[memArgIndex(ma)]
			if addr+8 > uint64(len(mem.data)) {
				return nil, nil, nil, nil, errors.New("wasm trap: out of bounds memory access")
			}
			binary.LittleEndian.PutUint64(mem.data[addr:], val)
		case wasm.InstrMemorySize:
			mem := in.memories[instr.Index]
			push(uint64(len(mem.data) / 65536))
		case wasm.InstrMemoryGrow:
			delta := uint64(uint32(pop()))
			mem := in.memories[instr.Index]
			cur := uint64(len(mem.data) / 65536)
			if cur+delta > 65536 || (mem.hasMax && cur+delta > mem.max) {
				push(uint64(0xffffffff))
			} else {
				mem.data = append(mem.data, make([]byte, delta*65536)...)
				push(cur)
			}

		// --- Constants & Numeric ---
		case wasm.InstrI32Const:
			push(uint64(uint32(instr.I32)))
		case wasm.InstrI64Const:
			push(uint64(instr.I64))
		case wasm.InstrF32Const:
			push(uint64(instr.F32Bits))
		case wasm.InstrF64Const:
			push(instr.F64Bits)
		case wasm.InstrI32Eqz:
			if uint32(pop()) == 0 {
				push(1)
			} else {
				push(0)
			}
		case wasm.InstrI32Eq:
			b, a := uint32(pop()), uint32(pop())
			push(boolU64(a == b))
		case wasm.InstrI32Ne:
			b, a := uint32(pop()), uint32(pop())
			push(boolU64(a != b))
		case wasm.InstrI32LtS:
			b, a := int32(pop()), int32(pop())
			push(boolU64(a < b))
		case wasm.InstrI32LtU:
			b, a := uint32(pop()), uint32(pop())
			push(boolU64(a < b))
		case wasm.InstrI32GtS:
			b, a := int32(pop()), int32(pop())
			push(boolU64(a > b))
		case wasm.InstrI32GtU:
			b, a := uint32(pop()), uint32(pop())
			push(boolU64(a > b))
		case wasm.InstrI32LeS:
			b, a := int32(pop()), int32(pop())
			push(boolU64(a <= b))
		case wasm.InstrI32LeU:
			b, a := uint32(pop()), uint32(pop())
			push(boolU64(a <= b))
		case wasm.InstrI32GeS:
			b, a := int32(pop()), int32(pop())
			push(boolU64(a >= b))
		case wasm.InstrI32GeU:
			b, a := uint32(pop()), uint32(pop())
			push(boolU64(a >= b))
		case wasm.InstrI64Eqz:
			push(boolU64(pop() == 0))
		case wasm.InstrI64Eq:
			b, a := pop(), pop()
			push(boolU64(a == b))
		case wasm.InstrI64Ne:
			b, a := pop(), pop()
			push(boolU64(a != b))
		case wasm.InstrI64LtS:
			b, a := int64(pop()), int64(pop())
			push(boolU64(a < b))
		case wasm.InstrI64LtU:
			b, a := pop(), pop()
			push(boolU64(a < b))
		case wasm.InstrI64GtS:
			b, a := int64(pop()), int64(pop())
			push(boolU64(a > b))
		case wasm.InstrI64GtU:
			b, a := pop(), pop()
			push(boolU64(a > b))
		case wasm.InstrI64LeS:
			b, a := int64(pop()), int64(pop())
			push(boolU64(a <= b))
		case wasm.InstrI64LeU:
			b, a := pop(), pop()
			push(boolU64(a <= b))
		case wasm.InstrI64GeS:
			b, a := int64(pop()), int64(pop())
			push(boolU64(a >= b))
		case wasm.InstrI64GeU:
			b, a := pop(), pop()
			push(boolU64(a >= b))
		case wasm.InstrI32Clz:
			push(uint64(bits.LeadingZeros32(uint32(pop()))))
		case wasm.InstrI32Ctz:
			push(uint64(bits.TrailingZeros32(uint32(pop()))))
		case wasm.InstrI32Popcnt:
			push(uint64(bits.OnesCount32(uint32(pop()))))
		case wasm.InstrI32Add:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a + b))
		case wasm.InstrI32Sub:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a - b))
		case wasm.InstrI32Mul:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a * b))
		case wasm.InstrI32DivS:
			b, a := int32(pop()), int32(pop())
			if b == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: integer divide by zero")
			}
			if a == math.MinInt32 && b == -1 {
				return nil, nil, nil, nil, errors.New("wasm trap: integer overflow")
			}
			push(uint64(uint32(a / b)))
		case wasm.InstrI32DivU:
			b, a := uint32(pop()), uint32(pop())
			if b == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: integer divide by zero")
			}
			push(uint64(a / b))
		case wasm.InstrI32RemS:
			b, a := int32(pop()), int32(pop())
			if b == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: integer divide by zero")
			}
			if a == math.MinInt32 && b == -1 {
				push(0)
			} else {
				push(uint64(uint32(a % b)))
			}
		case wasm.InstrI32RemU:
			b, a := uint32(pop()), uint32(pop())
			if b == 0 {
				return nil, nil, nil, nil, errors.New("wasm trap: integer divide by zero")
			}
			push(uint64(a % b))
		case wasm.InstrI32And:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a & b))
		case wasm.InstrI32Or:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a | b))
		case wasm.InstrI32Xor:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a ^ b))
		case wasm.InstrI32Shl:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a << (b & 31)))
		case wasm.InstrI32ShrS:
			b, a := uint32(pop()), int32(pop())
			push(uint64(uint32(a >> (b & 31))))
		case wasm.InstrI32ShrU:
			b, a := uint32(pop()), uint32(pop())
			push(uint64(a >> (b & 31)))
		case wasm.InstrI64Add:
			b, a := pop(), pop()
			push(a + b)
		case wasm.InstrI64Sub:
			b, a := pop(), pop()
			push(a - b)
		case wasm.InstrI64Mul:
			b, a := pop(), pop()
			push(a * b)
		case wasm.InstrI64And:
			b, a := pop(), pop()
			push(a & b)
		case wasm.InstrI64Or:
			b, a := pop(), pop()
			push(a | b)
		case wasm.InstrI64Xor:
			b, a := pop(), pop()
			push(a ^ b)
		case wasm.InstrI64Shl:
			b, a := pop(), pop()
			push(a << (b & 63))
		case wasm.InstrI64ShrS:
			b, a := pop(), int64(pop())
			push(uint64(a >> (b & 63)))
		case wasm.InstrI64ShrU:
			b, a := pop(), pop()
			push(a >> (b & 63))
		case wasm.InstrI32WrapI64:
			push(uint64(uint32(pop())))
		case wasm.InstrI64ExtendI32S:
			push(uint64(int64(int32(pop()))))
		case wasm.InstrI64ExtendI32U:
			push(uint64(uint32(pop())))
		case wasm.InstrF32Add:
			b, a := math.Float32frombits(uint32(pop())), math.Float32frombits(uint32(pop()))
			push(uint64(math.Float32bits(a + b)))
		case wasm.InstrF64Add:
			b, a := math.Float64frombits(pop()), math.Float64frombits(pop())
			push(math.Float64bits(a + b))
		default:
			return nil, nil, nil, nil, fmt.Errorf("wago: unsupported stack-switching opcode %s", instr.Kind)
		}
	}
	return nil, nil, nil, nil, nil
}

func memArgIndex(ma wasm.MemArg) uint32 {
	if ma.Mem != nil {
		return uint32(*ma.Mem)
	}
	return 0
}

func boolU64(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func ssValTypesToAPI(ts []wasm.ValType) []ValType {
	if len(ts) == 0 {
		return nil
	}
	out := make([]ValType, len(ts))
	for i, t := range ts {
		switch t {
		case wasm.I32:
			out[i] = ValI32
		case wasm.I64:
			out[i] = ValI64
		case wasm.F32:
			out[i] = ValF32
		case wasm.F64:
			out[i] = ValF64
		case wasm.V128:
			out[i] = ValV128
		default:
			out[i] = ValI64
		}
	}
	return out
}
