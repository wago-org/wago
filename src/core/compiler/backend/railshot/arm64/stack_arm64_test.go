//go:build (linux || darwin) && arm64

package arm64

import (
	"os"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Operand-stack arena sizing, ported from amd64/stack_test.go. The arena-capacity
// heuristics are shared verbatim with amd64 (identical constants and formulas), so
// these guard arm64's copy against drift; the pointer-stability invariant is
// covered by allocation_arm64_test.go.

func TestNewStackArenaDefaultCapacityArm64(t *testing.T) {
	s := newStack()
	if cap(s.first) != defaultStackArenaCap {
		t.Fatalf("stack arena cap = %d, want %d", cap(s.first), defaultStackArenaCap)
	}
}

func TestNewStackWithCapSizesFirstChunkArm64(t *testing.T) {
	for _, tc := range []struct {
		hint int
		want int
	}{
		{0, minStackArenaCap},
		{minStackArenaCap - 1, minStackArenaCap},
		{minStackArenaCap + 7, minStackArenaCap + 7},
		{defaultStackArenaCap + 1, defaultStackArenaCap + 1},
	} {
		s := newStackWithCap(tc.hint)
		if cap(s.first) != tc.want {
			t.Fatalf("newStackWithCap(%d) cap = %d, want %d", tc.hint, cap(s.first), tc.want)
		}
		if s.head == nil || s.head.next != sentinelNodeID || s.head.prev != sentinelNodeID {
			t.Fatalf("newStackWithCap(%d) did not initialize sentinel links", tc.hint)
		}
	}
}

func TestStackNodeIDsSurviveChunkGrowthArm64(t *testing.T) {
	s := newStackWithCap(minStackArenaCap)
	firstID, first := s.alloc()
	for s.chunkCount() == 1 {
		s.alloc()
	}
	secondID, second := s.alloc()
	if firstID == nilNodeID || secondID == nilNodeID || firstID == secondID {
		t.Fatalf("node IDs = %d, %d; want distinct nonzero IDs", firstID, secondID)
	}
	if s.node(firstID) != first || s.node(secondID) != second || s.id(first) != firstID || s.id(second) != secondID {
		t.Fatal("node ID changed identity after arena chunk growth")
	}
}

func TestOperandTapeMemoryReferencePayloadArm64(t *testing.T) {
	const displacement = -1 << 31
	const lastLocal = int(wasm.MaximumFunctionLocals) - 1
	load := memRefStorage(X12, displacement, 4, true, true, lastLocal, lastLocal-1).withMemUXTW()
	if load.memDisp() != displacement || load.memSize() != 4 || !load.memSigned() || !load.memUXTW() ||
		load.memBorrow() != lastLocal || load.memAliasLocal() != lastLocal-1 {
		t.Fatalf("packed signed load = %+v", load)
	}
	fload := fmemRefStorage(X13, -8, true, -1, lastLocal)
	if fload.typ != mtF64 || fload.memDisp() != -8 || fload.memSize() != 8 ||
		fload.memSigned() || fload.memUXTW() || fload.memBorrow() != -1 || fload.memAliasLocal() != lastLocal {
		t.Fatalf("packed floating-point load = %+v", fload)
	}
}

func TestStackCustomSidecarIsLazyAndClearedArm64(t *testing.T) {
	s := newStackWithCap(minStackArenaCap)
	_, ordinaryReserved := s.nodeMemory()
	e := s.pushValue(storage{kind: stReg, typ: mtCustom})
	s.setElemCold(e, nil, []Reg{1, 2})
	if e.st.cval == 0 || len(s.coldValues()) != 1 {
		t.Fatalf("custom sidecar index=%d len=%d, want nonzero and 1", e.st.cval, len(s.coldValues()))
	}
	if _, reserved := s.nodeMemory(); reserved <= ordinaryReserved {
		t.Fatalf("reserved node memory = %d, want more than ordinary %d", reserved, ordinaryReserved)
	}
	s.reset()
	if len(s.coldValues()) != 0 {
		t.Fatalf("reset custom sidecars = %d, want 0", len(s.coldValues()))
	}
	if stale := s.coldValues()[:cap(s.coldValues())][0]; stale.custom != nil || stale.vregs != nil {
		t.Fatalf("reset retained custom sidecar pointers: %+v", stale)
	}
}

func TestHintedStackGrowthMatchesLegacyRetentionArm64(t *testing.T) {
	const (
		firstCap = 386
		nodes    = 31_000
	)
	hinted, legacy := newStackWithCap(firstCap), newStack()
	for i := 1; i < nodes; i++ { // each stack already contains its sentinel
		hinted.alloc()
		legacy.alloc()
	}
	if hinted.chunkCount() < 2 || cap(*hinted.chunk(1)) != 768-firstCap {
		t.Fatalf("hinted fallback chunks = %v, want second cap %d", stackChunkCapsArm64(hinted), 768-firstCap)
	}
	if got, want := retainedStackArenaCapacityArm64(hinted), retainedStackArenaCapacityArm64(legacy); got != want {
		t.Fatalf("hinted retained capacity = %d, want legacy %d; hinted=%v legacy=%v", got, want, stackChunkCapsArm64(hinted), stackChunkCapsArm64(legacy))
	}
}

func TestSubDefaultHintPreservesGeometricGrowthArm64(t *testing.T) {
	const nodes = 2_000
	s := newStackWithCap(101)
	for i := 1; i < nodes; i++ {
		s.alloc()
	}
	want := []int{101, 27, 128, 256, 512, 1024}
	if got := stackChunkCapsArm64(s); !slices.Equal(got, want) {
		t.Fatalf("sub-default growth = %v, want %v", got, want)
	}
}

func TestStackFinishFunctionRetainsBoundedReusableOverflowArm64(t *testing.T) {
	const nodes = 2_000
	s := newStackWithCap(minStackArenaCap)
	for i := 1; i < nodes; i++ {
		s.alloc()
	}
	wantCapacity := retainedStackArenaCapacityArm64(s)
	if got := uint64(wantCapacity) * uint64(unsafe.Sizeof(elem{})); got >= shared.MaxRetainedStackArenaBytes {
		t.Fatalf("ordinary backing = %d bytes, want below retention limit", got)
	}
	if got := s.finishFunction(); got != 0 {
		t.Fatalf("ordinary function discarded %d bytes, want 0", got)
	}
	overflow := &(*s.chunk(1))[0]

	s.reset()
	for i := 1; i < 4; i++ {
		s.alloc()
	}
	if got := s.finishFunction(); got != 0 {
		t.Fatalf("tiny successor discarded %d bytes within budget", got)
	}

	s.reset()
	for i := 1; i < nodes; i++ {
		s.alloc()
	}
	if got := &(*s.chunk(1))[0]; got != overflow {
		t.Fatal("recurring ordinary demand did not reuse overflow backing")
	}
	if got := s.finishFunction(); got != 0 {
		t.Fatalf("recurring ordinary function discarded %d bytes, want 0", got)
	}

	giantNodes := int(shared.MaxRetainedStackArenaBytes/uint64(unsafe.Sizeof(elem{}))) + maxStackChunkCap
	s.reset()
	for i := 1; i < giantNodes; i++ {
		s.alloc()
	}
	oldOverflow := s.sidecar.overflow
	oldCapacity := retainedStackArenaCapacityArm64(s)
	keepCapacity := 0
	keep := 0
	for i, count := 0, s.chunkCount(); i < count; i++ {
		chunkBytes := uint64(cap(*s.chunk(i))) * uint64(unsafe.Sizeof(elem{}))
		if i != 0 && uint64(keepCapacity)*uint64(unsafe.Sizeof(elem{}))+chunkBytes > shared.MaxRetainedStackArenaBytes {
			break
		}
		keepCapacity += cap(*s.chunk(i))
		keep = i + 1
	}
	wantDiscarded := uint64(oldCapacity-keepCapacity) * uint64(unsafe.Sizeof(elem{}))
	if got := s.finishFunction(); got != wantDiscarded {
		t.Fatalf("giant overflow discarded %d bytes, want %d", got, wantDiscarded)
	}
	if s.chunkCount() != keep {
		t.Fatalf("retained chunks = %d, want %d", s.chunkCount(), keep)
	}
	for i := keep; i <= len(oldOverflow); i++ {
		if oldOverflow[i-1] != nil {
			t.Fatalf("discarded chunk %d still has a slice header", i)
		}
	}
	if stale := s.first[:cap(s.first)][1]; stale.prev != nilNodeID || stale.next != nilNodeID || stale.child0ID() != nilNodeID || stale.child1ID() != nilNodeID {
		t.Fatal("retained backing still points at prior-function nodes")
	}
}

func TestScratchResetsOperandIDsArm64(t *testing.T) {
	sc := scratch{stack: newStack()}
	id, _ := sc.stack.alloc()
	sc.fnState.regUser[0] = id
	sc.fnState.fregUser[0] = id
	sc.transient.tmpRoots = []nodeID{id}
	sc.transient.tmpDeferred = []deferredArg{{root: id}}

	sc.resetOperandScratch()
	if sc.fnState.regUser[0] != nilNodeID || sc.fnState.fregUser[0] != nilNodeID {
		t.Fatal("register-user table retained an operand node")
	}
	if len(sc.transient.tmpRoots) != 0 || len(sc.transient.tmpDeferred) != 0 {
		t.Fatal("scratch schedules retained active operand IDs")
	}
}

func TestWorkerOperandRetentionBudget(t *testing.T) {
	const limit = uint64(16 << 10)
	for _, mapped := range []bool{false, true} {
		t.Run(map[bool]string{false: "heap", true: "mapped"}[mapped], func(t *testing.T) {
			var arena *operandArena
			if mapped {
				arena = newOperandArenaWithLimit(limit)
				if arena == nil {
					t.Skip("operand mapping unavailable")
				}
				defer arena.close()
			}
			var stack stack
			stack.initWithArena(minStackArenaCap, arena)
			sc := scratch{stack: &stack, nodeRetainedLimit: uint32(limit)}
			for round := 0; round < 3; round++ {
				stack.reset()
				for i := 0; i < 5000; i++ {
					stack.alloc()
				}
				sc.finishStackFunction()
				_, retained := stack.nodeMemory()
				if retained > limit {
					t.Fatalf("round %d retained %d bytes, limit %d", round, retained, limit)
				}
				if arena != nil && (arena.used > len(arena.mapping) || len(arena.mapping) != int(limit)) {
					t.Fatalf("round %d mapped used=%d capacity=%d", round, arena.used, len(arena.mapping))
				}
				if arena != nil {
					end := 0
					for i := 0; i < stack.chunkCount(); i++ {
						chunk := *stack.chunk(i)
						end = max(end, shared.OperandChunkMappingEnd(arena.mapping, chunk[:cap(chunk)]))
					}
					if arena.used != end {
						t.Fatalf("round %d mapped used=%d, retained end=%d", round, arena.used, end)
					}
				}
			}
		})
	}
}

func TestParallelOperandLimitsBoundAggregate(t *testing.T) {
	for _, requested := range []int{1, 2, 3, 4, 16, 10000} {
		workers, limit, mapped := parallelOperandLimits(requested, true)
		if uint64(workers)*limit > shared.MaxRetainedStackArenaBytes || limit < uint64(minStackArenaCap)*uint64(unsafe.Sizeof(elem{})) {
			t.Fatalf("requested=%d workers=%d limit=%d", requested, workers, limit)
		}
		if mapped && limit%uint64(os.Getpagesize()) != 0 {
			t.Fatalf("mapped limit %d is not page aligned", limit)
		}
	}
}

func TestParallelWorkersRetainBoundedOperandNodes(t *testing.T) {
	workers, limit, _ := parallelOperandLimits(4, false)
	stacks := make([]stack, workers)
	for i := range stacks {
		stacks[i].initWithArena(minStackArenaCap, nil)
		for j := 0; j < 12000; j++ {
			stacks[i].alloc()
		}
		if discarded := stacks[i].finishFunctionWithLimit(limit); discarded == 0 {
			t.Fatalf("worker %d did not exercise the retention limit", i)
		}
	}
	var retained uint64
	for i := range stacks {
		_, bytes := stacks[i].nodeMemory()
		retained += bytes
	}
	if retained > shared.MaxRetainedStackArenaBytes {
		t.Fatalf("workers retained %d bytes, limit %d", retained, shared.MaxRetainedStackArenaBytes)
	}
}

func TestScratchNodeResourceStatsArm64(t *testing.T) {
	requireCompilerDiagnostics(t)
	nodes := int(shared.MaxRetainedStackArenaBytes/uint64(unsafe.Sizeof(elem{}))) + maxStackChunkCap
	sc := newScratchWithStackCap(minStackArenaCap)
	for i := 1; i < nodes; i++ {
		sc.stack.alloc()
	}
	peakCapacity := retainedStackArenaCapacityArm64(sc.stack)
	sc.finishStackFunction()
	retainedCapacity := retainedStackArenaCapacityArm64(sc.stack)

	elemBytes := uint64(unsafe.Sizeof(elem{}))
	ms := &ModuleStats{}
	ms.setNodeScratchStats(sc)
	if got, want := ms.Compile.NodeScratchReserved, uint64(minStackArenaCap)*elemBytes; got != want {
		t.Fatalf("initial node scratch = %d, want %d", got, want)
	}
	if got, want := ms.Compile.NodeScratchPeak, uint64(peakCapacity)*elemBytes; got != want {
		t.Fatalf("peak node scratch = %d, want %d", got, want)
	}
	if got, want := ms.Compile.NodeScratchRetained, uint64(retainedCapacity)*elemBytes; got != want {
		t.Fatalf("retained node scratch = %d, want %d", got, want)
	}
	if got, want := ms.Compile.NodeScratchDiscarded, uint64(peakCapacity-retainedCapacity)*elemBytes; got != want {
		t.Fatalf("discarded node scratch = %d, want %d", got, want)
	}
}

func retainedStackArenaCapacityArm64(s *stack) int {
	total := 0
	for i, count := 0, s.chunkCount(); i < count; i++ {
		total += cap(*s.chunk(i))
	}
	return total
}

func stackChunkCapsArm64(s *stack) []int {
	caps := make([]int, s.chunkCount())
	for i, count := 0, s.chunkCount(); i < count; i++ {
		caps[i] = cap(*s.chunk(i))
	}
	return caps
}

func TestStackArenaCapForBodyTinyFunctionArm64(t *testing.T) {
	s := newStackWithCap(stackArenaCapForBody(0, 0))
	if cap(s.first) != minStackArenaCap {
		t.Fatalf("tiny stack arena cap = %d, want %d", cap(s.first), minStackArenaCap)
	}
}

func TestStackArenaCapForBodyMediumFunctionArm64(t *testing.T) {
	const bodyLen = 64
	const locals = 12
	want := bodyLen/2 + locals/4 + 1
	s := newStackWithCap(stackArenaCapForBody(bodyLen, locals))
	if cap(s.first) != want {
		t.Fatalf("medium stack arena cap = %d, want %d", cap(s.first), want)
	}
}

func TestStackArenaCapForBodyLargeFunctionArm64(t *testing.T) {
	s := newStackWithCap(stackArenaCapForBody(1024, 128))
	want := stackArenaCapForBody(1024, 128)
	if cap(s.first) != want {
		t.Fatalf("large stack arena cap = %d, want %d", cap(s.first), want)
	}
}

func TestInitialChunkCacheOwnsNoPointers(t *testing.T) {
	var check func(reflect.Type)
	check = func(typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Array:
			check(typ.Elem())
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				check(typ.Field(i).Type)
			}
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		default:
			t.Fatalf("cached node contains %v", typ)
		}
	}
	check(reflect.TypeOf(initialStackChunk{}))
	if got := unsafe.Sizeof(initialStackChunk{}); got != 6<<10 {
		t.Fatalf("cache bytes=%d", got)
	}
}

func TestInitialChunkCacheExclusiveAndCleared(t *testing.T) {
	prior := idleInitialStackChunk.Swap(nil)
	defer idleInitialStackChunk.Store(prior)
	a, b := newStack(), newStack()
	ah, bh := a.head, b.head
	if ah == bh {
		t.Fatal("live stacks alias")
	}
	_, node := a.alloc()
	node.st = storage{kind: stConst, cval: 12345, typ: mtI64, meta: 31}
	node.next = 123
	sc := scratch{stack: a}
	sc.fnState.regUser[0] = sc.stack.id(node)
	sc.transient.tmpRoots = []nodeID{a.id(node)}
	sc.cacheInitialStackChunk()
	if sc.fnState.regUser[0] != nilNodeID || len(sc.transient.tmpRoots) != 0 || a.head != nil || a.first != nil {
		t.Fatal("return retained owner links")
	}
	b.cacheInitialChunk()
	c := newStack()
	if c.head != ah || c.head == bh {
		t.Fatal("cache did not retain exactly its first chunk")
	}
	_, fresh := c.alloc()
	if *fresh != (elem{}) {
		t.Fatalf("stale node survived cache reuse: %+v", fresh)
	}
	other := newStack()
	if other.head == c.head {
		t.Fatal("cache lent one chunk to two live stacks")
	}
}

func TestInitialChunkCacheConcurrentOwnership(t *testing.T) {
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for trial := 0; trial < 100; trial++ {
				sc := newScratch()
				var nodes [16]*elem
				value := int64(worker*1000 + trial + 1)
				for i := range nodes {
					_, nodes[i] = sc.stack.alloc()
					nodes[i].st.cval = value
				}
				runtime.Gosched()
				for _, node := range nodes {
					if node.st.cval != value {
						t.Errorf("cache lent active storage: got %d, want %d", node.st.cval, value)
						return
					}
				}
				sc.cacheInitialStackChunk()
			}
		}(worker)
	}
	wg.Wait()
}

func TestRewindCanonicalOperandsReusesDetachedArena(t *testing.T) {
	f := fn{s: newStackWithCap(16)}
	for i := 0; i < 128; i++ {
		f.s.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(i)})
	}
	f.setDepthTypesWithGCRoots([]machineType{mtV128, mtI64}, []bool{false, true})
	if !f.s.rewindPending || f.s.cur == 0 {
		t.Fatal("canonical frame did not leave a detached arena suffix")
	}
	f.rewindOperandsAtBoundary()
	if f.s.rewindPending || f.s.cur != 0 {
		t.Fatal("canonical rewind did not reuse the initial chunk")
	}
	first := f.s.node(f.s.head.next)
	second := f.s.node(first.next)
	if first.st.kind != stSlot || first.st.typ != mtV128 || first.st.aux != 0 || first.st.hasGCRoot() ||
		second.st.kind != stSlot || second.st.typ != mtI64 || second.st.aux != 2 || !second.st.hasGCRoot() ||
		second.next != sentinelNodeID {
		t.Fatalf("incorrect canonical frame after rewind: first=%+v second=%+v", first.st, second.st)
	}
}

func TestEmptyOperandStackRequestsSafeRewind(t *testing.T) {
	if profileEnabled || regallocCheckEnabled {
		t.Skip("empty-stack rewinds are disabled in instrumented builds")
	}
	s := newStackWithCap(16)
	f := fn{s: s}
	for i := 0; i < 128; i++ {
		s.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(i)})
	}
	for s.back() != nil {
		s.erase(s.back())
	}
	if !s.rewindPending || s.cur == 0 {
		t.Fatal("empty overflowed stack did not request a rewind")
	}
	f.rewindOperandsAtBoundary()
	if s.rewindPending || s.cur != 0 || s.head.next != sentinelNodeID || s.head.prev != sentinelNodeID {
		t.Fatal("empty-stack rewind did not restore the initial arena")
	}
	value := s.pushValue(storage{kind: stConst, typ: mtI32, cval: 42})
	if s.back() != value || value.st.cval != 42 {
		t.Fatal("reused arena lost its new value")
	}
}

func TestRewindLiveOperandTree(t *testing.T) {
	if profileEnabled || regallocCheckEnabled {
		t.Skip("live-tree rewinds are disabled in instrumented builds")
	}
	s := newStackWithCap(16)
	f := fn{s: s}
	for i := 0; i < 128; i++ {
		s.alloc()
	}
	left := s.pushValue(storage{kind: stConst, typ: mtI32, cval: 7})
	right := s.pushValue(storage{kind: stConst, typ: mtI32, cval: 42})
	id, root := s.alloc()
	root.st = deferredStorage(opAdd, mtI32, s.id(left), s.id(right), 1, 0)
	s.push(id, root)
	if !s.rewindPending {
		t.Fatal("overflow did not request a rewind")
	}
	f.rewindOperandsAtBoundary()
	if s.cur != 0 || s.pendingDeferred != 1 {
		t.Fatal("live tree did not move to the initial arena")
	}
	root = s.back()
	if !root.isDeferred() || root.deferredOp() != opAdd || s.arg0(root).st.cval != 7 || s.arg1(root).st.cval != 42 {
		t.Fatalf("rewind changed deferred tree: %+v", root)
	}
}

func TestRewindPreservesOwnedRegisters(t *testing.T) {
	if profileEnabled || regallocCheckEnabled {
		t.Skip("live-tree rewinds are disabled in instrumented builds")
	}
	s := newStackWithCap(16)
	f := fn{s: s}
	for i := 0; i < 128; i++ {
		s.alloc()
	}
	f.regUser[0] = s.id(s.pushValue(storage{kind: stReg, typ: mtI32, reg: X0, cval: 9}))
	f.fregUser[1] = s.id(s.pushValue(storage{kind: stReg, typ: mtF64, reg: Reg(1), cval: 42}))
	f.rewindOperandsAtBoundary()
	if s.cur != 0 || f.regUser[0] != 2 || f.fregUser[1] != 3 || s.node(f.regUser[0]).st.cval != 9 || s.node(f.fregUser[1]).st.cval != 42 {
		t.Fatal("rewind did not remap register-owned values")
	}
}

func TestRewindRejectsDetachedRegisterOwner(t *testing.T) {
	s := newStackWithCap(16)
	f := fn{s: s}
	for i := 0; i < 128; i++ {
		s.alloc()
	}
	id, value := s.alloc()
	value.st = storage{kind: stReg, typ: mtI32, reg: X0, cval: 9}
	f.regUser[0] = id
	f.rewindOperandsAtBoundary()
	if s.cur == 0 || f.regUser[0] != id || s.node(id).st.cval != 9 {
		t.Fatal("rewind changed a detached register owner")
	}
}
