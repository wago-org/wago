//go:build linux && amd64

package amd64

import (
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestRecycleEmptyOperandArenaPreservesLiveOwners(t *testing.T) {
	for _, kind := range []string{"control-prefix", "deferred-if-prefix", "integer-register", "float-register"} {
		t.Run(kind, func(t *testing.T) {
			sc := newScratchWithStackCap(defaultStackArenaCap)
			f := &sc.fnState
			f.sc, f.s = sc, sc.stack
			f.ctrl = []ctrlFrame{{}}
			node := f.s.alloc()
			switch kind {
			case "control-prefix":
				f.ctrl[0].height = 1
				f.nonzeroCtrlHeights = 1
			case "deferred-if-prefix":
				fr := ctrlFrame{kind: cfIf, flags: ctrlIfDeferredPrefix}
				f.ensureCtrlMerge(&fr).baseTypeTop = node
				f.pushCtrl(&fr)
			case "integer-register":
				f.regUser[0] = node
			case "float-register":
				f.fregUser[0] = node
			}
			f.rewindOperandArena()
			if len(f.s.chunks[0]) != 2 {
				t.Fatal("rewound arena with a live owner")
			}
		})
	}
}

func TestRecycleEmptyOperandArenaClearsTransientHandles(t *testing.T) {
	sc := newScratchWithStackCap(defaultStackArenaCap)
	f := &sc.fnState
	f.sc, f.s = sc, sc.stack
	f.ctrl = []ctrlFrame{{}, {}, {}}
	node := f.s.alloc()
	sc.transient.tmpRoots = []*elem{node}
	sc.transient.tmpBelow = []*elem{node}
	sc.transient.tmpDeferred = []deferredArg{{root: node}}
	f.transient = sc.transient
	sc.transient.tmpRoots, sc.transient.tmpBelow, sc.transient.tmpDeferred = nil, nil, nil
	// Force backing growth after transferring ownership, as compilation does.
	f.tmpRoots = append(f.tmpRoots, node)
	f.tmpBelow = append(f.tmpBelow, node)
	f.tmpDeferred = append(f.tmpDeferred, deferredArg{root: node})
	f.tmpRootsWritten, f.tmpBelowWritten, f.tmpDeferredWritten = 2, 2, 2
	f.rewindOperandArena()
	if len(f.s.chunks[0]) != 1 || f.s.next(f.s.head) != f.s.head || f.s.prev(f.s.head) != f.s.head {
		t.Fatal("did not restore empty sentinel")
	}
	for i := range f.tmpRoots {
		if f.tmpRoots[i] != nil || f.tmpBelow[i] != nil || f.tmpDeferred[i].root != nil {
			t.Fatal("retained current function node handles after backing growth")
		}
	}
}

func TestRewindCanonicalOperandArenaReclaimsMappedPages(t *testing.T) {
	sc := newCompileScratch(defaultStackArenaCap)
	sc.mappedOperands = true
	sc.ensureTargetStack()
	s := sc.stack
	if s.arena == nil {
		t.Skip("mapped operand arena unavailable")
	}
	defer closeOperandArena(s.arena)
	f := &sc.fnState
	f.sc, f.s = sc, s
	f.ctrl = []ctrlFrame{{kind: cfFunc}, {kind: cfBlock, height: 1, flags: ctrlBaseTypesSet}}
	f.nonzeroCtrlHeights = 1
	for i := range 4096 {
		s.alloc().st.cval = int64(i + 1)
	}
	f.setDepthTypesWithGCRoots([]machineType{mtI64, mtV128}, []bool{true, false})
	if !s.rewindPending {
		t.Fatal("canonical frame did not schedule a rewind")
	}
	mapping := s.arena.Mapping()
	page := syscall.Getpagesize()
	pages := s.activeOperandMappingEnd() / page
	if pages < 5 {
		t.Fatalf("not enough mapped pages for reclamation: %d", pages)
	}
	resident := func() []byte {
		flags := make([]byte, pages)
		_, _, errno := syscall.Syscall(syscall.SYS_MINCORE, uintptr(unsafe.Pointer(unsafe.SliceData(mapping))),
			uintptr(pages*page), uintptr(unsafe.Pointer(unsafe.SliceData(flags))))
		runtime.KeepAlive(mapping)
		if errno != 0 {
			t.Fatalf("mincore: %v", errno)
		}
		return flags
	}
	for i, flag := range resident() {
		if flag&1 == 0 {
			t.Fatalf("tape page %d was never populated", i)
		}
	}
	f.rewindOperandArena()
	base, top := s.next(s.head), s.back()
	if s.rewindPending || s.cur != 0 || !s.canonicalSlots || s.logicalDepth != 2 || !s.hasGCRoots ||
		base.st.typ != mtI64 || base.st.slotIndex() != 0 || !base.st.hasGCRoot() ||
		top.st.typ != mtV128 || top.st.slotIndex() != 1 || top.st.hasGCRoot() {
		t.Fatalf("rewind lost the canonical live stack: base=%+v top=%+v", base, top)
	}
	for i, flag := range resident() {
		if got, want := flag&1 != 0, i == 0; got != want {
			t.Fatalf("tape page %d residency = %v, want %v", i, got, want)
		}
	}
}

func TestNestedStatementArenaBoundedByLiveDemand(t *testing.T) {
	if profileEnabled {
		t.Skip("source profiling preserves node identities")
	}
	requireCompilerDiagnostics(t)
	const statements = 10000
	body := []byte{0, 0x02, 0x40, 0x03, 0x40} // no locals; block; loop
	for range statements {
		body = append(body, 0x41, 0, 0x01, 0x1a)
	}
	body = append(body, 0x0b, 0x0b, 0x0b)
	m := benchDecodeValidateModule(t, benchModuleBytes([]benchFuncDef{{body: body}}, false))
	var stats ModuleStats
	cm, err := CompileModuleWith(m, CompileOptions{Workers: 1, Stats: &stats})
	if err != nil {
		t.Fatal(err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
	assertArenaRecycled(t, &stats)
	want := uint64(defaultStackArenaCap) * uint64(unsafe.Sizeof(elem{}))
	if stats.Compile.NodeScratchPeak > want {
		t.Fatalf("node peak %d exceeds live-demand bound %d", stats.Compile.NodeScratchPeak, want)
	}
}

// The nop prevents adjacent literal/drop folding from bypassing node allocation.
func recycleStatements(body []byte) []byte {
	for range 600 {
		body = append(body, 0x41, 0, 0x01, 0x1a)
	}
	return body
}

func TestRecycledArenaNestedBranchExecution(t *testing.T) {
	body := []byte{0, 0x02, 0x7f, 0x20, 0, 0x04, 0x7f} // block(result i32); if(result i32)
	body = recycleStatements(body)
	body = append(body, 0x41, 17, 0x0c, 1, 0x05) // 17; br outer; else
	body = recycleStatements(body)
	body = append(body, 0x41, 23, 0x0b, 0x0b, 0x0b)
	m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
	assertModuleArenaRecycled(t, m)
	for _, tc := range []struct{ arg, want uint64 }{{0, 23}, {1, 17}} {
		if got := runAmd64u(t, m, tc.arg); got != tc.want {
			t.Fatalf("arg %d: got %d, want %d", tc.arg, got, tc.want)
		}
	}
}

func TestCanonicalArenaReusedAcrossNonemptyJoins(t *testing.T) {
	// The first parameter stays live below every arm and is returned
	// unchanged. The joins provide canonical homes without emptying the tape.
	body := []byte{0, 0x20, 0}
	for range 12 {
		body = append(body, 0x20, 1, 0x04, 0x40)
		body = recycleStatements(body)
		body = append(body, 0x05)
		body = recycleStatements(body)
		body = append(body, 0x0b)
	}
	body = append(body, 0x0b)
	m := mod1(t, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
	for _, branch := range []uint64{0, 1} {
		if got := runAmd64u(t, m, 42, branch); got != 42 {
			t.Fatalf("branch %d returned %d, want 42", branch, got)
		}
	}
	if !diagnosticsEnabled || profileEnabled {
		return
	}
	var stats ModuleStats
	cm, err := CompileModuleWith(m, CompileOptions{Workers: 1, Stats: &stats})
	if err != nil {
		t.Fatal(err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
	assertArenaRecycled(t, &stats)
	if stats.Compile.NodeScratchPeak > 96<<10 {
		t.Fatalf("canonical joins retained %d tape bytes", stats.Compile.NodeScratchPeak)
	}
}

func TestRecycledArenaBlockParametersAndResults(t *testing.T) {
	// Type0 is (i32)->i32, also the block signature. Consume its parameter
	// into a local, reclaim while its height is zero, then return that local.
	body := []byte{1, 1, 0x7f, 0x20, 0, 0x02, 0, 0x21, 1}
	body = recycleStatements(body)
	body = append(body, 0x20, 1, 0x0b, 0x0b)
	m := mod1(t, []wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}, body)
	assertModuleArenaRecycled(t, m)
	if got := runAmd64u(t, m, 42); got != 42 {
		t.Fatalf("got %d, want42", got)
	}
}

func assertArenaRecycled(t *testing.T, stats *ModuleStats) {
	t.Helper()
	if diagnosticsEnabled && !profileEnabled && stats.Funcs[0].Peephole["operand-arena-recycle"] == 0 {
		t.Fatal("production driver did not recycle operand arena")
	}
}

func assertModuleArenaRecycled(t *testing.T, m *wasm.Module) {
	t.Helper()
	if !diagnosticsEnabled || profileEnabled {
		return
	}
	var stats ModuleStats
	cm, err := CompileModuleWith(m, CompileOptions{Workers: 1, Stats: &stats})
	if err != nil {
		t.Fatal(err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}
	assertArenaRecycled(t, &stats)
}

// A wide prior use leaves handles beyond the current length. Clean that written
// prefix once, then retain the capacity without visiting it at each checkpoint.
func TestRecycleArenaClearsWrittenPrefixOnce(t *testing.T) {
	sc := newScratchWithStackCap(defaultStackArenaCap)
	f := &sc.fnState
	f.sc, f.s = sc, sc.stack
	node := f.s.alloc()
	f.tmpRoots = make([]*elem, 1, 4096)
	f.tmpBelow = make([]*elem, 1, 4096)
	f.tmpDeferred = make([]deferredArg, 0, 4096)
	f.tmpRoots[:4096][4095] = node
	f.tmpBelow[:4096][4095] = node
	f.tmpDeferred[:4096][4095].root = node
	f.tmpRootsWritten, f.tmpBelowWritten, f.tmpDeferredWritten = 4096, 4096, 4096
	f.rewindOperandArena()
	if f.tmpRoots[:4096][4095] != nil || f.tmpBelow[:4096][4095] != nil || f.tmpDeferred[:4096][4095].root != nil {
		t.Fatal("retained stale handles beyond current length")
	}
	if f.tmpRootsWritten != 0 || f.tmpBelowWritten != 0 || f.tmpDeferredWritten != 0 {
		t.Fatal("cleanup did not reset written prefixes")
	}
	// A later shallow use dirties only one slot, despite retained wide buffers.
	node = f.s.alloc()
	f.tmpRoots[0], f.tmpBelow[0] = node, node
	f.tmpDeferred[:1][0].root = node
	f.tmpRootsWritten, f.tmpBelowWritten, f.tmpDeferredWritten = 1, 1, 1
	f.rewindOperandArena()
	if f.tmpRoots[0] != nil || f.tmpBelow[0] != nil || f.tmpDeferred[:1][0].root != nil {
		t.Fatal("retained shallow-use handles")
	}
}

func TestRecyclerControlEligibilityTracksPushAndEnd(t *testing.T) {
	sc := newScratchWithStackCap(defaultStackArenaCap)
	f := &sc.fnState
	f.sc, f.s, f.a = sc, sc.stack, sc.asm
	f.ctrl = []ctrlFrame{{kind: cfFunc}}
	f.unreachable = true // end the synthetic frames without emitting operands
	for _, height := range []int{2, 0, 1} {
		f.pushCtrl(&ctrlFrame{kind: cfBlock, height: height})
	}
	if f.nonzeroCtrlHeights != 2 {
		t.Fatalf("got %d prefix owners, want 2", f.nonzeroCtrlHeights)
	}
	for _, want := range []int{1, 1, 0} {
		if err := f.opEnd(); err != nil {
			t.Fatal(err)
		}
		if f.nonzeroCtrlHeights != want {
			t.Fatalf("got %d prefix owners after end, want %d", f.nonzeroCtrlHeights, want)
		}
	}
}
