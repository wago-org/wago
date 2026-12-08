//go:build arm64

package arm64

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func TestControlMergeRecordIsPointerFree(t *testing.T) {
	var pointerFree func(reflect.Type) bool
	pointerFree = func(typ reflect.Type) bool {
		switch typ.Kind() {
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				if !pointerFree(typ.Field(i).Type) {
					return false
				}
			}
			return true
		case reflect.Array:
			return pointerFree(typ.Elem())
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			return true
		default:
			return false
		}
	}
	if !pointerFree(reflect.TypeOf(ctrlFrameMerge{})) {
		t.Fatal("common control merge record contains a pointer")
	}
}

func TestControlFunctionRetentionDropsLinkedBuffers(t *testing.T) {
	for _, workers := range []int{1, 4} {
		_, nodeLimit, _ := parallelOperandLimits(workers, false)
		limit := int(min(uint64(idleControlBufferBytes), nodeLimit/16))
		var sc scratch
		sc.nodeRetainedLimit = uint32(nodeLimit)
		sc.ctrl = make([]ctrlFrame, 0, limit/int(unsafe.Sizeof(ctrlFrame{})))
		sc.fnState.ctrl = sc.ctrl
		sc.ctrlMerges = make([]ctrlFrameMerge, 0, 1)
		sc.ctrlExtras = make([]ctrlFrameMergeExtra, 0, 1)
		sc.ctrlRoots = make([]ctrlFrameRoots, 0, 1)
		sc.finishControlFunction()
		if sc.ctrl == nil || sc.ctrlMerges == nil || sc.ctrlExtras == nil || sc.ctrlRoots == nil {
			t.Fatalf("workers=%d: dropped buffers within their limit", workers)
		}
		// A stale frame can hold an index into the merge sidecar. Growing any
		// linked buffer past its share must discard every buffer together.
		sc.ctrlMerges = make([]ctrlFrameMerge, 0, limit/int(unsafe.Sizeof(ctrlFrameMerge{}))+1)
		sc.ctrlExtraFree = 1
		sc.finishControlFunction()
		if sc.ctrl != nil || sc.fnState.ctrl != nil || sc.ctrlMerges != nil || sc.ctrlExtras != nil || sc.ctrlRoots != nil || sc.ctrlExtraFree != 0 {
			t.Fatalf("workers=%d: retained part of an oversized control arena", workers)
		}
		if sc.controlScratchDiscarded == 0 || sc.controlMergeDiscarded == 0 {
			t.Fatalf("workers=%d: missing discard accounting", workers)
		}
		if diagnosticsEnabled && (sc.controlScratchPeak == 0 || sc.controlMergePeak == 0) {
			t.Fatalf("workers=%d: missing peak accounting", workers)
		}
	}
}

func TestCtrlFrameSize(t *testing.T) {
	if got, want := unsafe.Sizeof(ctrlFrame{}), uintptr(72); got != want {
		t.Fatalf("ctrlFrame size = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(ctrlFrameMerge{}), uintptr(64); got != want {
		t.Fatalf("ctrlFrameMerge size = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(ctrlFrameRoots{}), uintptr(24); got != want {
		t.Fatalf("ctrlFrameRoots size = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(ctrlFrameEH{}), uintptr(32); got != want {
		t.Fatalf("ctrlFrameEH size = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(ehCatchClause{}), uintptr(20); got != want {
		t.Fatalf("ehCatchClause size = %d, want %d", got, want)
	}
}

func TestCountedLoopMetadataSharesLoopSetWordArm64(t *testing.T) {
	for _, countedFirst := range []bool{false, true} {
		var merge ctrlFrameMerge
		if countedFirst {
			if !merge.setCountedLoop(37) {
				t.Fatal("failed to encode counted-loop local")
			}
			merge.setLoopSet(123, 19)
		} else {
			merge.setLoopSet(123, 19)
			if !merge.setCountedLoop(37) {
				t.Fatal("failed to encode counted-loop local")
			}
		}
		if counter, ok := merge.countedLoop(); !ok || counter != 37 {
			t.Fatalf("countedFirst=%t: counter = %d, %t; want 37, true", countedFirst, counter, ok)
		}
		if !merge.hasLoopSet() || merge.loopSetStart != 123 || merge.loopSetCount() != 19 {
			t.Fatalf("countedFirst=%t: loop set = start %d count %d known %t", countedFirst, merge.loopSetStart, merge.loopSetCount(), merge.hasLoopSet())
		}
	}
}

func TestControlGCRootSegmentsShareBackingArm64(t *testing.T) {
	var f fn
	fr := ctrlFrame{height: 2, paramN: 2, resultN: 2}
	flags := f.ensureFrameGCRootFlags(&fr)
	flags[1], flags[2] = true, true
	fr.set(ctrlHasBaseGCRoots, true)
	fr.set(ctrlHasParamGCRoots, true)
	f.setFrameResultGCRoot(&fr, 1)

	base, params, results := f.frameBaseGCRoots(&fr), f.frameParamGCRoots(&fr), f.frameResultGCRoots(&fr)
	if len(base) != 2 || base[0] || !base[1] {
		t.Fatalf("base roots = %v, want [false true]", base)
	}
	if len(params) != 2 || !params[0] || params[1] {
		t.Fatalf("parameter roots = %v, want [true false]", params)
	}
	if len(results) != 2 || results[0] || !results[1] {
		t.Fatalf("result roots = %v, want [false true]", results)
	}
}

func TestCaptureControlGCRootSegmentsArm64(t *testing.T) {
	f := fn{s: newStack(), gcFrameRoots: &shared.GCFrameRootPlan{Candidate: true}}
	base := f.s.pushValue(storage{})
	base.st.setGCRoot(true)
	param := f.s.pushValue(storage{})
	param.st.setGCRoot(true)
	fr := ctrlFrame{height: 1, paramN: 1, resultN: 1}
	f.captureGCFrameShape(&fr)

	if got := f.frameBaseGCRoots(&fr); len(got) != 1 || !got[0] {
		t.Fatalf("base roots = %v, want [true]", got)
	}
	if got := f.frameParamGCRoots(&fr); len(got) != 1 || !got[0] {
		t.Fatalf("parameter roots = %v, want [true]", got)
	}
	if got := f.frameResultGCRoots(&fr); got != nil {
		t.Fatalf("result roots = %v, want nil", got)
	}
}

func TestScalarBlockResultUsesInlineFrameTypeArm64(t *testing.T) {
	var f fn
	params, results, types, res0, err := f.blockType(wasm.NewReader([]byte{0x7f}))
	if err != nil {
		t.Fatal(err)
	}
	if params != nil || results != nil || types != nil || res0 != mtI32 {
		t.Fatalf("scalar block type = %v/%v/%v/%v, want nil/nil/nil/i32", params, results, types, res0)
	}
	fr := ctrlFrame{resultN: 1, res0: res0}
	var storage [1]machineType
	got := fr.appendResultTypes(storage[:0])
	if len(got) != 1 || got[0] != mtI32 {
		t.Fatalf("inline result types = %v, want [i32]", got)
	}
}

func TestControlBaseTypeArenaArm64(t *testing.T) {
	var f fn
	outer := ctrlFrame{}
	inner := ctrlFrame{}
	f.setFrameBaseTypes(&outer, []machineType{mtI32, mtV128})
	f.setFrameBaseTypes(&inner, []machineType{mtF64})
	f.releaseFrameBaseTypes(&ctrlFrame{}) // unreachable frames never acquire arena storage

	if got := f.frameBaseTypes(&outer); len(got) != 2 || got[0] != mtI32 || got[1] != mtV128 {
		t.Fatalf("outer base types = %v, want [i32 v128]", got)
	}
	if got := f.frameBaseTypes(&inner); len(got) != 1 || got[0] != mtF64 {
		t.Fatalf("inner base types = %v, want [f64]", got)
	}

	f.releaseFrameBaseTypes(&inner)
	f.releaseFrameBaseTypes(&outer)
	if f.controlBaseTypeN != 0 {
		t.Fatalf("released arena length = %d, want 0", f.controlBaseTypeN)
	}
	reused := ctrlFrame{}
	f.setFrameBaseTypes(&reused, []machineType{mtI64, mtF32})
	if got := f.frameBaseTypes(&reused); len(got) != 2 || got[0] != mtI64 || got[1] != mtF32 {
		t.Fatalf("reused base types = %v, want [i64 f32]", got)
	}
}

func TestControlBaseTypeArenaColdFallbackArm64(t *testing.T) {
	f := fn{controlBaseTypeN: uint8(maxScratchFunctionResults)}
	fr := ctrlFrame{resultN: 1, res0: mtI64}
	f.setFrameBaseTypes(&fr, []machineType{mtI32})
	if !fr.has(ctrlColdBaseTypes) {
		t.Fatal("overflow frame did not use cold type storage")
	}
	if got := f.frameBaseTypes(&fr); len(got) != 1 || got[0] != mtI32 {
		t.Fatalf("cold base types = %v, want [i32]", got)
	}
	if got := fr.appendResultTypes(nil); len(got) != 1 || got[0] != mtI64 {
		t.Fatalf("cold result types = %v, want [i64]", got)
	}
	f.releaseFrameBaseTypes(&fr)
	if f.controlBaseTypeN != uint8(maxScratchFunctionResults) {
		t.Fatalf("cold release changed arena length to %d", f.controlBaseTypeN)
	}
	typed := ctrlFrame{paramN: 1, resultN: 2, types: []machineType{mtF32, mtI32, mtF64}}
	f.setFrameBaseTypes(&typed, []machineType{mtV128})
	if got := typed.appendParameterTypes(nil); len(got) != 1 || got[0] != mtF32 {
		t.Fatalf("cold parameter types = %v, want [f32]", got)
	}
	if got := typed.appendResultTypes(nil); len(got) != 2 || got[0] != mtI32 || got[1] != mtF64 {
		t.Fatalf("cold multi-result types = %v, want [i32 f64]", got)
	}
}

func TestControlBaseTypeArenaRejectsOutOfOrderReleaseArm64(t *testing.T) {
	var f fn
	outer := ctrlFrame{}
	inner := ctrlFrame{}
	f.setFrameBaseTypes(&outer, []machineType{mtI32})
	f.setFrameBaseTypes(&inner, []machineType{mtI64})
	defer func() {
		if recover() == nil {
			t.Fatal("out-of-order release did not panic")
		}
	}()
	f.releaseFrameBaseTypes(&outer)
}

func TestFrameEndSitesInlinePairArm64(t *testing.T) {
	var f fn
	fr := ctrlFrame{kind: cfIf, controlSite: 99}
	f.appendFrameEnd(&fr, 4, false)
	f.appendFrameEnd(&fr, 12, true)
	if f.ctrlExtra(&fr) != nil {
		t.Fatal("inline end sites allocated overflow storage")
	}
	f.appendFrameEnd(&fr, 20, false)
	if f.ctrlExtra(&fr) == nil {
		t.Fatal("overflow end site did not allocate extra storage")
	}
	first, second, overflow := f.frameEndSites(&fr)
	if first != 5 {
		t.Fatalf("first packed end site = %#x, want %#x", first, uint32(5))
	}
	if second != frameEndConditional|13 {
		t.Fatalf("second packed end site = %#x, want %#x", second, frameEndConditional|13)
	}
	if len(overflow) != 1 || overflow[0] != 21 {
		t.Fatalf("overflow packed end sites = %#x, want [0x15]", overflow)
	}
	if fr.controlSite != 99 {
		t.Fatalf("if false-edge site = %d, want 99", fr.controlSite)
	}
	extra := f.ctrlExtra(&fr)
	f.releaseCtrlMerge(&fr)
	if got := f.ctrlExtra(&fr); got != extra || got.ends != nil || got.coldEdges != nil || got.eh != nil {
		t.Fatal("released merge did not clear and reuse its extra storage")
	}
}

func TestBoundedPinCandidateOrderingArm64(t *testing.T) {
	var storage [3]gpCand
	top := 0
	for _, candidate := range []gpCand{
		{global: true, idx: 0, score: 5},
		{idx: 0, score: 5},
		{global: true, idx: 1, score: 9},
		{idx: 2, score: 9},
		{idx: 1, score: 1},
	} {
		top = insertGPCandidate(storage[:], top, candidate)
	}
	want := []gpCand{{idx: 2, score: 9}, {global: true, idx: 1, score: 9}, {idx: 0, score: 5}}
	if top != len(want) {
		t.Fatalf("GP candidate count = %d, want %d", top, len(want))
	}
	for i := range want {
		if storage[i] != want[i] {
			t.Fatalf("GP candidate %d = %+v, want %+v", i, storage[i], want[i])
		}
	}

	scores := []uint32{3, 9, 9, 1}
	var localsStorage [2]uint16
	localCount := 0
	for _, local := range []uint16{3, 2, 0, 1} {
		localCount = insertLocalCandidate(localsStorage[:], localCount, local, scores)
	}
	if locals := localsStorage[:localCount]; len(locals) != 2 || locals[0] != 1 || locals[1] != 2 {
		t.Fatalf("local candidates = %v, want [1 2]", locals)
	}
}

func TestIntrusiveReturnPatchChainArm64(t *testing.T) {
	a := &a64.Asm{}
	f := fn{a: a, sc: &scratch{asm: a}}
	sites := make([]int, 3)
	for i := range sites {
		sites[i] = a.Branch()
		f.appendReturnSite(sites[i])
	}
	target := a.Len()
	f.patchReturnSites()
	for _, site := range sites {
		got, ok := branchTarget(site, rdWord(a.B, site))
		if !ok || got != target {
			t.Fatalf("return at %d targets %d/%v, want %d/true", site, got, ok, target)
		}
	}
}

func TestPackedLocStatesArm64(t *testing.T) {
	var states packedLocStates
	want := []locState{lsReg, lsStackReg, lsMem, lsConstZero, lsConstZero, lsMem, lsStackReg, lsReg, lsMem}
	for i, state := range want {
		states.set(i, state)
	}
	for i, state := range want {
		if got := states.get(i); got != state {
			t.Fatalf("state %d = %d, want %d", i, got, state)
		}
	}
	states.set(63, lsMem)
	if got := states.get(63); got != lsMem {
		t.Fatalf("state 63 = %d, want %d", got, lsMem)
	}
	if got, wantBytes := unsafe.Sizeof(states), uintptr(24); got != wantBytes {
		t.Fatalf("packed bytes = %d, want %d", got, wantBytes)
	}
}

func TestConvergeEdgeRecordsHighestPinnedLocalArm64(t *testing.T) {
	locals := make([]localDef, 64)
	for i := range locals {
		locals[i].reg = regNone
	}
	locals[63] = localDef{reg: X19, state: lsMem}
	f := fn{
		usesCalls:       true,
		nLocals:         len(locals),
		locals:          locals,
		pinnedLocalMask: maskOf(X19),
	}
	var target packedLocStates
	f.convergeEdgeTo(&target)
	if target.empty() || target.get(63) != lsMem {
		t.Fatalf("highest-local merge state = %v, want local 63 memory-only", target)
	}
}

func TestConvergeEdgeWithoutPinnedLocalsSkipsSnapshotArm64(t *testing.T) {
	f := fn{
		usesCalls: true,
		nLocals:   8,
		locals:    make([]localDef, 8),
	}
	var target packedLocStates
	f.convergeEdgeTo(&target)
	if !target.empty() {
		t.Fatalf("merge state = %v, want empty", target)
	}
}

func TestPushCtrlReusesMergeSlotAtDepth(t *testing.T) {
	f := fn{ctrl: make([]ctrlFrame, 0, 1)}
	first := ctrlFrame{height: 1}
	firstState := packedLocStates{}
	firstState.set(0, lsStackReg)
	f.ensureCtrlMerge(&first).branchState = firstState
	first.set(ctrlHasBaseGCRoots, true)
	f.ensureCtrlRoots(&first).flags = []bool{true}
	f.pushCtrl(&first)
	f.releaseCtrlMerge(&f.ctrl[0])
	f.ctrl = f.ctrl[:0]

	next := ctrlFrame{height: 2}
	nextState := packedLocStates{}
	nextState.set(1, lsMem)
	f.ensureCtrlMerge(&next).branchState = nextState
	next.set(ctrlHasBaseGCRoots, true)
	f.ensureCtrlRoots(&next).flags = []bool{false, true}
	f.pushCtrl(&next)

	if got, want := len(f.scratchState().ctrlMerges), 1; got != want {
		t.Fatalf("merge sidecar length = %d, want %d", got, want)
	}
	if got, want := f.ctrl[0].mergeIndex, uint32(1); got != want {
		t.Fatalf("merge index = %d, want %d", got, want)
	}
	if got, want := next.mergeIndex, uint32(1); got != want {
		t.Fatalf("caller merge index = %d, want %d", got, want)
	}
	if got, want := f.frameBranchState(&f.ctrl[0]).get(1), lsMem; got != want {
		t.Fatalf("moved branch state = %d, want %d", got, want)
	}
	if got := f.frameBaseGCRoots(&f.ctrl[0]); len(got) != 2 || got[0] || !got[1] {
		t.Fatalf("moved GC roots = %v, want [false true]", got)
	}
	f.releaseCtrlMerge(&next)
	if got := f.frameBranchState(&f.ctrl[0]); !got.empty() {
		t.Fatalf("released branch state = %v, want empty", got)
	}
	if got := f.frameBaseGCRoots(&f.ctrl[0]); got != nil {
		t.Fatalf("released GC roots = %v, want nil", got)
	}
}

func TestMovedControlMergeRecyclesExtraSlot(t *testing.T) {
	f := fn{ctrl: make([]ctrlFrame, 0, 1)}
	first := ctrlFrame{}
	f.ensureCtrlExtra(&first).ends = []uint32{1}
	f.pushCtrl(&first)
	f.releaseCtrlMerge(&f.ctrl[0])
	f.ctrl = f.ctrl[:0]

	next := ctrlFrame{}
	f.ensureCtrlExtra(&next).ends = []uint32{2}
	f.pushCtrl(&next)
	if got := f.ctrlExtra(&f.ctrl[0]).ends; len(got) != 1 || got[0] != 2 {
		t.Fatalf("moved merge extra = %v, want [2]", got)
	}
	inner := ctrlFrame{}
	f.ensureCtrlExtra(&inner).ends = []uint32{3}
	if got := len(f.scratchState().ctrlExtras); got != 2 {
		t.Fatalf("sidecar grew to %d records, want 2", got)
	}
	if got := f.ctrlExtra(&f.ctrl[0]).ends; len(got) != 1 || got[0] != 2 {
		t.Fatalf("recycling changed the live merge extra: %v", got)
	}
	if got := f.ctrlExtra(&inner).ends; len(got) != 1 || got[0] != 3 {
		t.Fatalf("recycled merge extra = %v, want [3]", got)
	}
}

func TestGCRootFlagsAvoidsAllFalseBacking(t *testing.T) {
	f := fn{s: newStack()}
	roots := make([]nodeID, 3)
	for i := range roots {
		roots[i], _ = f.s.alloc()
	}
	middle := f.s.node(roots[1])
	middle.setElemKind(ekDeferred)
	if got := f.gcRootFlags(roots); got != nil {
		t.Fatalf("all-false roots = %v, want nil", got)
	}
	middle.setElemKind(ekValue)
	middle.st.setGCRoot(true)
	got := f.gcRootFlags(roots)
	if len(got) != len(roots) || got[0] || !got[1] || got[2] {
		t.Fatalf("roots = %v, want [false true false]", got)
	}
}

func TestEndSitePoolRetentionIsBoundedArm64(t *testing.T) {
	var f fn
	for range maxRetainedEndsBufs + 3 {
		f.freeEndsBuf(make([]uint32, 0, 1))
	}
	if got := len(f.scratchState().endsPool); got != maxRetainedEndsBufs {
		t.Fatalf("retained end-site buffers = %d, want %d", got, maxRetainedEndsBufs)
	}

	f.scratchState().endsPool = nil
	f.freeEndsBuf(make([]uint32, 0, maxRetainedEndsBufSites+1))
	if f.scratchState().endsPool != nil {
		t.Fatal("oversized end-site buffer was retained")
	}
}

func TestReserveLocalScratchArm64(t *testing.T) {
	sc := &scratch{}
	sc.reserveLocalScratch(7)
	if cap(sc.fnState.localType) != 7 || cap(sc.fnState.localSlot) != 7 || cap(sc.fnState.locals) != 7 {
		t.Fatalf("local scratch capacities = %d/%d/%d, want 7/7/7", cap(sc.fnState.localType), cap(sc.fnState.localSlot), cap(sc.fnState.locals))
	}
}

func TestInnermostLoopTracksControlNesting(t *testing.T) {
	f := fn{}
	check := func() {
		t.Helper()
		want := false
		for i := len(f.ctrl) - 1; i >= 0; i-- {
			if f.ctrl[i].kind == cfLoop {
				want = f.ctrl[i].has(ctrlLoopCallFree)
				break
			}
		}
		if got := f.inCallFreeLoop(); got != want {
			t.Fatalf("depth %d: call-free = %v, want %v", len(f.ctrl), got, want)
		}
	}
	kinds := []ctrlKind{cfFunc, cfLoop, cfBlock, cfTry, cfLoop, cfIf, cfLoop, cfBlock}
	for i, kind := range kinds {
		fr := ctrlFrame{kind: kind}
		fr.set(ctrlLoopCallFree, i == 1 || i == 6)
		f.pushCtrl(&fr)
		check()
	}
	for len(f.ctrl) != 0 {
		f.popCtrl()
		check()
	}
}

func TestLoopSetScanKeepsImmediatesNestingAndWideLocals(t *testing.T) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	// Float immediate bytes must not be mistaken for local writes or calls.
	body := []byte{0x43, 0x21, 0x22, 0x10, 0x0b, 0x03, 0x40,
		0x21, 63, 0x22, 64, 0x21, 63, 0x21, 0xff, 0xff, 3, 0x0b,
		0x21, 1, 0x20, 0x80, 0x80, 4}
	for op := byte(0x45); op <= 0xc4; op++ {
		kind, ok := wasm.ImmediateFreeInstructionKind(op)
		if !ok || loopInstructionMayCall(kind) || usesBulkScratch(kind) {
			t.Fatalf("numeric fast path includes effectful/invalid opcode %x", op)
		}
		body = append(body, op)
	}
	body = append(body, 0x0b, 0x10, 0) // call after the matching end is outside
	r := wasm.ReaderFrom(append([]byte{0}, body...))
	_ = r.JumpTo(1)
	got, calls := scanLoopSetLocals(&r, classifier, []uint16{900, 901}, nil)
	want := []uint16{900, 901, 1, 63, 64, 65535}
	if calls || r.Offset() != 1 || len(got) != len(want) {
		t.Fatalf("scan = %v, calls=%v, offset=%d", got, calls, r.Offset())
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("scan = %v, want %v", got, want)
		}
	}
	for _, body := range [][]byte{{0x21}, {0x21, 0x80, 0x80, 4, 0x0b}, {0x10, 0, 0x0b}, {0x40, 0, 0x0b}, {0x26, 0, 0x0b}, {0x41, 0x80}, {0x42, 0x80}, {0x43, 0, 0, 0}, {0x44, 0, 0, 0, 0, 0, 0, 0}} {
		r := wasm.ReaderFrom(body)
		_, calls := scanLoopSetLocals(&r, classifier, nil, nil)
		if !calls || r.Offset() != 0 {
			t.Fatalf("effectful/malformed loop %x admitted: calls=%v offset=%d", body, calls, r.Offset())
		}
	}
}

func TestLoopSetScanScalarMemoryImmediates(t *testing.T) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	var body []byte
	for op := byte(0x28); op <= 0x3e; op++ {
		// The alignment and offset look like a loop end and a call opcode;
		// neither may be interpreted as an instruction.
		body = append(body, op, 0x0b, 0x10)
	}
	body = append(body, 0x21, 7, 0x0b)
	r := wasm.ReaderFrom(body)
	got, calls := scanLoopSetLocals(&r, classifier, nil, nil)
	if calls || len(got) != 1 || got[0] != 7 || r.Offset() != 0 {
		t.Fatalf("scan = %v, calls=%v, offset=%d", got, calls, r.Offset())
	}
	for _, malformed := range [][]byte{{0x28}, {0x28, 0}, {0x28, 0x40, 0x80}} {
		r := wasm.ReaderFrom(malformed)
		if _, calls := scanLoopSetLocals(&r, classifier, nil, nil); !calls || r.Offset() != 0 {
			t.Fatalf("malformed loop %x admitted: calls=%v, offset=%d", malformed, calls, r.Offset())
		}
	}
}

func TestLoopSetScanUnusedImmediateEffects(t *testing.T) {
	classifier := wasm.NewModuleInstructionClassifier(nil, true)
	for _, instruction := range [][]byte{
		{0x00}, {0x01}, {0x05}, {0x0c, 0x90, 0}, {0x0d, 0x8b, 0},
		{0x0e, 1, 0x8b, 0, 0x90, 0}, {0x0f}, {0x1a}, {0x1b}, {0x1c, 1, 0x7f},
		{0x23, 0x8b, 0}, {0x24, 0x90, 0},
		{0x10, 0x8b, 0}, {0x11, 0x90, 0, 0}, {0x12, 0x90, 0},
		{0x13, 0x8b, 0, 0}, {0x14, 0x90, 0}, {0x15, 0x8b, 0}, {0x40, 0},
	} {
		decoded := wasm.ReaderFrom(instruction[1:])
		var immediate wasm.InstructionImmediate
		if err := classifier.ClassifyInto(&decoded, instruction[0], &immediate); err != nil {
			t.Fatalf("classify %x: %v", instruction, err)
		}
		if usesBulkScratch(immediate.Kind) || scopedConstTableBarrier(immediate.Kind) {
			t.Fatalf("instruction %x requires a scoped barrier", instruction)
		}
		body := append(append([]byte{}, instruction...), 0x21, 9, 0x0b, 0x21, 10, 0x0b)
		for _, collect := range []bool{false, true} {
			var uses *scopedLoopConstUses
			if collect {
				uses = &scopedLoopConstUses{mask: 1}
			}
			r := wasm.ReaderFrom(body)
			sets, calls := scanLoopSetLocals(&r, classifier, nil, uses)
			if len(sets) != 1 || sets[0] != 9 || calls != loopInstructionMayCall(immediate.Kind) || r.Offset() != 0 {
				t.Fatalf("scan %x, collect=%v: sets=%v calls=%v offset=%d", instruction, collect, sets, calls, r.Offset())
			}
			if uses != nil && (uses.blocked || uses.mask != 1) {
				t.Fatalf("instruction %x invalidated scoped constants", instruction)
			}
		}
	}
}

func TestPackLocalStatesMatchesIncrementalSnapshots(t *testing.T) {
	for seed := uint32(0); seed < 32; seed++ {
		for count := 0; count <= 64; count++ {
			var locals [64]localDef
			var want packedLocStates
			random := seed
			for x := 0; x < count; x++ {
				random = random*1664525 + 1013904223
				locals[x].state = locState(random >> 30)
				want.set(x, locals[x].state)
			}
			if got := packLocalStates(locals[:count]); got != want {
				t.Fatalf("seed=%d count=%d: packed=%+v want=%+v", seed, count, got, want)
			}
		}
	}
}
