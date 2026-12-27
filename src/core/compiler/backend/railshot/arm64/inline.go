// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"
	"sort"
	"strings"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// Inline-candidate detection (analysis + reporting phase). This computes, for
// every local function, whether it is a good target to splice into its call
// sites, plus a module-level report surfaced via WAGO_EXPLAIN. It performs NO
// codegen change — it is the analysis a later transform phase will consume, and
// it lets us see exactly what (and how much) would inline before touching the
// register allocator.
//
// The conservative candidate class (matching the agreed heuristic) is a small,
// non-recursive LEAF function with a register-ABI int-only signature: the
// classic tiny accessor/helper where the call sequence dominates the actual
// work. Leaf-ness (no calls at all) subsumes non-recursion and rules out
// call_indirect / return_call cycles, so the whole class is trivially safe to
// reason about — an inline of such a body cannot re-enter the inliner.

// inlineSmallBodyBytes is the tiny-helper ceiling always inlined without
// consuming the per-caller expanded-inline growth budget.
const inlineSmallBodyBytes = 16

// inlineMaxBodyBytes is the default encoded-body-size ceiling for ordinary
// leaf candidates. Helpers larger than inlineSmallBodyBytes are bounded per
// caller by inlineMaxCallerGrowthBytes so code size and compile time stay
// tightly controlled. Tune via WAGO_INLINE_MAXBYTES for controlled experiments.
const inlineMaxBodyBytes = 80

// inlineMaxCallerGrowthBytes caps the total encoded Wasm bytes spliced from
// expanded (> inlineSmallBodyBytes) leaf helpers into any single caller.
const inlineMaxCallerGrowthBytes = 1024

// inlineCallSeqBytes is a rough per-call-site machine-code cost for the call
// sequence an inline removes (arg staging + call + result handling). Used only
// to estimate the saved bytes in the report, so an approximate constant is fine.
const inlineCallSeqBytes = 24

// Keep the common distinct-target set on the stack. The fixed bound caps
// linear comparisons; callers above it retain exact behavior through a map.
const inlineLinearSeenTargets = 8

// Reuse ordinary caller base maps across functions without allowing one caller
// with a very large inline plan to establish module-lifetime map high-water.
const maxRetainedInlineBases = 64

// inlineDeadBodyEnabled is the rollout/measurement oracle for module-layout
// omission of fully spliced, non-addressable compact callees.
var inlineDeadBodyEnabled = true

var inlineMaxBytes = inlineMaxBodyBytes

var compactInlineMaxBytesOverride = -1

func compactInlineBodyLimit(policy CodegenPolicy) int {
	if compactInlineMaxBytesOverride >= 0 {
		return compactInlineMaxBytesOverride
	}
	return int(policy.MaxCompactInlineBodyBytes)
}

// inlineFacts are the per-function facts the candidacy decision needs.
type inlineFacts struct {
	bodyBytes      int      // encoded body size (proxy for inlined code growth)
	calleeCount    int      // number of direct `call` instructions in the body
	callees        []uint32 // direct call target func indices (global indexing)
	hasControlCall bool     // call_indirect / return_call* / call_ref (inline blocker)
	hasLoop        bool
	hasControlFlow bool // any block/loop/if/else/br*/return/unreachable
	moduleEH       bool // requires caller EH frame planning, so cannot yet inline
	touchesMem     bool // any linear-memory op (load/store/size/grow/bulk)
	touchesGlobal  bool // any global.get/global.set
	params         int
	results        int
	declaredLocals int
	callSites      int
	regABIFits     bool // signature fits the register ABI (int, float, or mixed)
	regABIIntOnly  bool // signature fits the int-only register ABI
	boundedTuple   bool // small numeric tuple leaf, including structured loops
}

// straightLine reports a body with no control flow at all: it is a single basic
// block ending in the function `end`. Such a callee needs no synthetic control
// frame or edge convergence to inline — the Phase-2 transform class.
func (f inlineFacts) straightLine() bool { return !f.hasControlFlow }

// InlineCandidateInfo is one local function's entry in the report.
type InlineCandidateInfo struct {
	FuncIdx   int    // global function index
	Name      string // display name (from the name section, or func#N)
	BodyBytes int    // encoded body size
	Params    int
	Results   int
	CallSites int    // number of direct call sites targeting this function
	Candidate bool   // meets the conservative inline-candidate class
	Reason    string // why it is (or is not) a candidate
}

// InlineReport is the module-level inline-candidate analysis.
type InlineReport struct {
	Funcs                   []InlineCandidateInfo // one entry per local function
	NumCandidates           int
	TotalInlinableCallSites int // Σ candidate.CallSites
	EstBytesAdded           int // rough: Σ callSites*bodyBytes over candidates
	EstBytesSaved           int // rough: Σ callSites*inlineCallSeqBytes over candidates
	MaxBodyBytes            int // the size ceiling in effect
}

// AnalyzeInlineCandidates runs the inline-candidate detection over a module's
// local functions and returns the report. It is pure analysis (no compilation)
// so it is safe to call independently — e.g. from tooling or tests.
func AnalyzeInlineCandidates(m *wasm.Module) (*InlineReport, error) {
	return analyzeInlineCandidates(m, currentCodegenPolicy())
}

func analyzeInlineCandidates(m *wasm.Module, policy CodegenPolicy) (*InlineReport, error) {
	importedFuncs := m.ImportedFuncCount()
	n := len(m.Code)
	facts := make([]inlineFacts, n)
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range m.Code {
		f, err := scanInlineFacts(m, m.Code[i], i, importedFuncs, classifier)
		if err != nil {
			return nil, fmt.Errorf("function %d inline scan: %w", i, err)
		}
		facts[i] = f
	}

	// Call-site counts: for every direct call anywhere in the module, tally the
	// target. Indexed by global function index.
	callSites := make([]int, importedFuncs+n)
	for i := range facts {
		for _, callee := range facts[i].callees {
			if int(callee) < len(callSites) {
				callSites[callee]++
			}
		}
	}

	maxBodyBytes := inlineMaxBytes
	if policy.CompactNative {
		maxBodyBytes = compactInlineBodyLimit(policy)
	}
	rep := &InlineReport{MaxBodyBytes: maxBodyBytes}
	rep.Funcs = make([]InlineCandidateInfo, n)
	for i := range facts {
		globalIdx := importedFuncs + i
		info := InlineCandidateInfo{
			FuncIdx:   globalIdx,
			Name:      funcDisplayName(m, i, importedFuncs),
			BodyBytes: facts[i].bodyBytes,
			Params:    facts[i].params,
			Results:   facts[i].results,
			CallSites: callSites[globalIdx],
		}
		facts[i].callSites = callSites[globalIdx]
		if recursiveInlineFactsCandidate(m, i, facts[i], policy) {
			info.Candidate, info.Reason = true, fmt.Sprintf("bounded self-recursive depth=%d, %dB, %d site(s)", recursiveInlineDepth, facts[i].bodyBytes, callSites[globalIdx])
		} else {
			info.Candidate, info.Reason = inlineDecision(facts[i], callSites[globalIdx], policy)
		}
		if info.Candidate {
			rep.NumCandidates++
			rep.TotalInlinableCallSites += info.CallSites
			rep.EstBytesAdded += info.CallSites * facts[i].bodyBytes
			rep.EstBytesSaved += info.CallSites * inlineCallSeqBytes
		}
		rep.Funcs[i] = info
	}
	return rep, nil
}

// inlineClass applies the conservative candidate class to a function's own facts
// (independent of how often it is called) and returns the verdict plus a one-line
// reason. Expanded tuple candidates additionally require a call-free caller
// plan before their private register homes can be reserved.
func inlineClass(f inlineFacts, policy CodegenPolicy) (bool, string) {
	switch {
	case f.moduleEH:
		return false, "requires exception-handling frame"
	case policy.CompactNative && !compactInlineOK(f, policy):
		return false, "native compaction requires proved native-byte win"
	case f.hasControlCall:
		return false, "has call_indirect/return_call"
	case f.calleeCount > 0:
		// Non-leaf callees (ones that themselves call) are excluded: inlining them
		// injects a real call into the caller's straight-line region, whose arg
		// staging interacts with the guard-page pinned-local exclusion and explicit-
		// mode register pressure in ways that regressed sqlite/bignum. Leaf-only keeps
		// the transform to bodies that add no call machinery.
		return false, fmt.Sprintf("non-leaf (%d call(s))", f.calleeCount)
	case !f.regABIFits:
		return false, "signature not reg-ABI"
	case f.inlineIntegerTuple(policy):
		return true, ""
	case f.hasLoop:
		// A leaf callee that contains a LOOP is excluded: splicing its loop into the
		// caller's hot region adds sustained register pressure and code size, while
		// straight-line and simple-branch leaf helpers retain the ordinary inline win.
		return false, "leaf callee contains a loop"
	case f.bodyBytes > inlineMaxBytes:
		return false, fmt.Sprintf("too big (%dB > %dB)", f.bodyBytes, inlineMaxBytes)
	default:
		return true, ""
	}
}

func compactInlineOK(f inlineFacts, policy CodegenPolicy) bool {
	return !f.moduleEH && !f.hasControlCall && f.calleeCount == 0 &&
		f.callSites == 1 && f.straightLine() && f.bodyBytes <= compactInlineBodyLimit(policy) &&
		f.params <= 1 && f.results <= 1 && f.declaredLocals == 0 &&
		!f.touchesMem && !f.touchesGlobal
}

// inlineDecision layers the call-site gate on inlineClass for the report (a
// class member with no call sites is unused, not inlinable).
func inlineDecision(f inlineFacts, callSites int, policy CodegenPolicy) (bool, string) {
	if ok, reason := inlineClass(f, policy); !ok {
		return false, reason
	}
	if callSites == 0 {
		return false, "no call sites"
	}
	loop := ""
	if f.hasLoop {
		loop = ", has loop"
	}
	sl := ""
	if !f.straightLine() {
		sl = ", has control flow"
	}
	return true, fmt.Sprintf("leaf, %dB, %d site(s)%s%s", f.bodyBytes, callSites, loop, sl)
}

// scanInlineFacts collects a single local function's inline facts, from the
// byte-backed body (the DecodeModule path) or the AST body (frontend/test path).
func scanInlineFacts(m *wasm.Module, fn wasm.Func, localIdx, importedFuncs int, classifier wasm.ModuleInstructionClassifier) (inlineFacts, error) {
	var f inlineFacts
	if ft, ok := m.LocalFuncType(localIdx); ok {
		f.params = len(ft.Params)
		f.results = len(ft.Results)
		f.regABIFits = sigFitsRegABI(ft)
		f.regABIIntOnly = f.regABIFits && sigIsIntOnly(ft)
	}
	for _, run := range fn.Locals.Runs {
		f.declaredLocals += int(run.Count)
	}
	if len(fn.BodyBytes) != 0 {
		if err := scanInlineFactsBytesWithClassifier(fn.BodyBytes, &f, classifier); err != nil {
			return f, err
		}
		f.boundedTuple = boundedIntegerTupleBody(fn, f, classifier)
		return f, nil
	}
	scanInlineFactsAST(fn.Body.Instrs, &f)
	return f, nil
}

func scanInlineFactsBytes(body []byte, f *inlineFacts) error {
	return scanInlineFactsBytesWithClassifier(body, f, wasm.ModuleInstructionClassifier{})
}

func scanInlineFactsBytesWithClassifier(body []byte, f *inlineFacts, classifier wasm.ModuleInstructionClassifier) error {
	f.bodyBytes = len(body)
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return err
		}
		if shared.InstructionNeedsInlineBoundary(op, wasm.InstrInvalid) {
			f.hasControlFlow = true
		}
		if shared.InstructionNeedsEHFrame(op, wasm.InstrInvalid) {
			f.moduleEH = true
		}
		switch op {
		case 0x23, 0x24: // global.get / global.set
			f.touchesGlobal = true
		}
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return err
		}
		if shared.InstructionNeedsInlineBoundary(op, imm.Kind) {
			f.hasControlFlow = true
		}
		if shared.InstructionNeedsEHFrame(op, imm.Kind) {
			f.moduleEH = true
		}
		if imm.TouchesMemory || imm.UsesBulkMemory {
			f.touchesMem = true
		}
		switch imm.Kind {
		case wasm.InstrCall:
			f.calleeCount++
			f.callees = append(f.callees, imm.Index)
		case wasm.InstrCallIndirect, wasm.InstrReturnCall, wasm.InstrReturnCallIndirect,
			wasm.InstrCallRef, wasm.InstrReturnCallRef:
			f.hasControlCall = true
		case wasm.InstrLoop:
			f.hasLoop = true
		}
	}
	return nil
}

func scanInlineFactsAST(instrs []wasm.Instruction, f *inlineFacts) {
	for i := range instrs {
		in := &instrs[i]
		if shared.InstructionNeedsInlineBoundary(0, in.Kind) {
			f.hasControlFlow = true
		}
		if shared.InstructionNeedsEHFrame(0, in.Kind) {
			f.moduleEH = true
		}
		switch in.Kind {
		case wasm.InstrCall:
			f.calleeCount++
			f.callees = append(f.callees, in.Index)
		case wasm.InstrCallIndirect, wasm.InstrReturnCall, wasm.InstrReturnCallIndirect,
			wasm.InstrCallRef, wasm.InstrReturnCallRef:
			f.hasControlCall = true
		case wasm.InstrLoop:
			f.hasLoop, f.hasControlFlow = true, true
			scanInlineFactsAST(in.Body().Instrs, f)
		case wasm.InstrBlock:
			f.hasControlFlow = true
			scanInlineFactsAST(in.Body().Instrs, f)
		case wasm.InstrIf:
			f.hasControlFlow = true
			scanInlineFactsAST(in.Then(), f)
			scanInlineFactsAST(in.Else(), f)
		case wasm.InstrBr, wasm.InstrBrIf, wasm.InstrBrTable, wasm.InstrReturn, wasm.InstrUnreachable:
			f.hasControlFlow = true
		case wasm.InstrGlobalGet, wasm.InstrGlobalSet:
			f.touchesGlobal = true
		default:
			if instrTouchesMemory(in.Kind) {
				f.touchesMem = true
			}
		}
	}
}

// String renders the inline-candidate report for WAGO_EXPLAIN. Candidates are
// listed first (by descending call-site count), then a compact tally of the
// most common reasons functions were rejected.
func (r *InlineReport) String() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "inline candidates: %d/%d functions, %d inlinable call site(s), ~%dB added / ~%dB call-seq saved (<=%dB bodies)\n",
		r.NumCandidates, len(r.Funcs), r.TotalInlinableCallSites, r.EstBytesAdded, r.EstBytesSaved, r.MaxBodyBytes)

	cands := make([]InlineCandidateInfo, 0, r.NumCandidates)
	rejected := make(map[string]int)
	for _, f := range r.Funcs {
		if f.Candidate {
			cands = append(cands, f)
		} else {
			rejected[reasonBucket(f.Reason)]++
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].CallSites > cands[j].CallSites })
	for _, f := range cands {
		fmt.Fprintf(&b, "  INLINE  %-28s  %d->%d  %s\n", truncName(f.Name), f.Params, f.Results, f.Reason)
	}
	if len(rejected) > 0 {
		buckets := make([]string, 0, len(rejected))
		for k := range rejected {
			buckets = append(buckets, k)
		}
		sort.SliceStable(buckets, func(i, j int) bool { return rejected[buckets[i]] > rejected[buckets[j]] })
		b.WriteString("  rejected:")
		for _, k := range buckets {
			fmt.Fprintf(&b, " %s=%d", k, rejected[k])
		}
		b.WriteString("\n")
	}
	return b.String()
}

// reasonBucket collapses a per-function reason to its category (dropping the
// numeric detail) for the rejected tally.
func reasonBucket(reason string) string {
	switch {
	case strings.HasPrefix(reason, "non-leaf"):
		return "non-leaf"
	case strings.HasPrefix(reason, "too big"):
		return "too-big"
	case strings.HasPrefix(reason, "has call_indirect"):
		return "indirect/return-call"
	case strings.HasPrefix(reason, "signature"):
		return "non-int-sig"
	case strings.HasPrefix(reason, "no call sites"):
		return "unused"
	default:
		return reason
	}
}

func truncName(s string) string {
	const max = 28
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

// --- Phase 2: the inline transform (WAGO_INLINE) ---

// inlineEnabled gates the actual splice transform. Detection/reporting above
// runs regardless. It defaults on because Impart-style AS rules spend real time
// in tiny string/range helpers where the call sequence dominates; set
// WAGO_INLINE=0/off/false to disable it for A/B runs.
var inlineEnabled = true

// Recursive inlining admits one deliberately narrow non-leaf class: a
// small, numeric, single-function module whose direct calls can only target
// itself. Each call site is expanded at most two levels; deeper calls remain native
// calls. Separate parameter homes preserve outer values across nested splices.
const recursiveInlineDepth = 2

var recursiveInlineEnabled = true

// inlineTarget is a callee that will be spliced at its call sites: a straight-line
// leaf with an int-only register-ABI signature and a small body.
type inlineTarget struct {
	body           []byte // the callee's expression bytecode (ends in the terminating `end`)
	globalIdx      int    // global function index (what a `call` immediate names)
	localDeclBytes uint32
	typeStart      uint32
	localTypeEnd   uint32
	resultTypeEnd  uint32
	params         uint32 // param count (callee locals 0..params-1)
	res0           machineType
	touchesMem     bool  // the body has a linear-memory op (drives the caller's guard-page pin exclusion)
	touchesGlob    bool  // the body reads or writes a global
	hasCtrl        bool  // the body has control flow → splice through a synthetic boundary frame
	omitStandalone bool  // module layout may omit this unreachable standalone body
	scalarLeaf     bool  // bounded read-only integer scalar helper
	pairLeaf       bool  // bounded parameter-only native integer pair
	tupleControl   bool  // bounded integer tuple leaf with private local homes
	tailZeroMask   uint8 // declared local bits requiring zero initialization in a tail loop
}

const inlineRecursiveFlag = uint32(1 << 31)
const inlineTailLoopFlag = uint32(1 << 30)

var tailLoopInlineEnabled = true

func (t *inlineTarget) tailLoop() bool {
	return buildfeatures.TailCall != 0 && t.params&inlineTailLoopFlag != 0
}

func (t *inlineTarget) recursive() bool { return t.params&inlineRecursiveFlag != 0 }
func (t *inlineTarget) usesExpandedBudget() bool {
	return len(t.body) > inlineSmallBodyBytes && !t.tupleControl && !t.tailLoop() && !t.recursive()
}
func (t *inlineTarget) paramCount() int {
	return int(t.params &^ (inlineRecursiveFlag | inlineTailLoopFlag))
}

// inlineTargetData keeps the dense local-function lookup separate from the
// pointer-rich records for admitted callees. Most modules have many functions
// but few inline targets, so one 32-bit slot per function is materially smaller
// than one target (and three slice headers) per function.
type inlineTargetData struct {
	slots   []uint32 // local function index -> targets index + 1; zero is not admitted
	targets []inlineTarget
	types   []machineType
}

// inlineTargetInvalid marks a candidate pruned after construction. Keeping its
// compact slot lets transitive omission analysis inspect the original candidate
// without making it reachable to ordinary call-site lookup.
const inlineTargetInvalid = uint32(1 << 31)

type inlineTargetTable struct {
	first      int
	data       *inlineTargetData
	classifier wasm.ModuleInstructionClassifier
}

func (ts inlineTargetTable) localTypes(t *inlineTarget) []machineType {
	return ts.data.types[t.typeStart:t.localTypeEnd:t.localTypeEnd]
}

func (ts inlineTargetTable) resultTypes(t *inlineTarget) []machineType {
	return ts.data.types[t.localTypeEnd:t.resultTypeEnd:t.resultTypeEnd]
}

func recursiveInlineFactsCandidate(m *wasm.Module, i int, facts inlineFacts, policy CodegenPolicy) bool {
	if !recursiveInlineEnabled || policy.CompactNative || len(m.Code) != 1 || m.ImportedFuncCount() != 0 || i != 0 ||
		facts.hasControlCall || facts.hasLoop || facts.touchesMem || facts.touchesGlobal || !facts.regABIIntOnly ||
		facts.declaredLocals != 0 || facts.bodyBytes > 64 || len(facts.callees) == 0 || len(facts.callees) > 2 {
		return false
	}
	for _, callee := range facts.callees {
		if callee != 0 {
			return false
		}
	}
	return true
}

// pruneNestedSizeInlineTargets prevents transitive body omission without a
// transitive inline-local plan. If an admitted parent directly calls another
// body slated for omission, splicing only the parent would transplant that call
// into a caller that did not reserve the child's inline locals. Keep the parent
// standalone; its own compile can then inline and safely eliminate the child.
func pruneNestedSizeInlineTargets(m *wasm.Module, targets *inlineTargetTable) {
	if targets.empty() {
		return
	}
	for targetIndex := range targets.data.targets {
		target := &targets.data.targets[targetIndex]
		localIdx := target.globalIdx - targets.first
		if len(m.Code[localIdx].BodyBytes) == 0 {
			continue
		}
		r := wasm.NewReader(m.Code[localIdx].BodyBytes)
		var imm wasm.InstructionImmediate
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil || targets.classifier.ClassifyInto(r, op, &imm) != nil {
				targets.data.slots[localIdx] |= inlineTargetInvalid
				break
			}
			if imm.Kind != wasm.InstrCall {
				continue
			}
			calleeLocal := int(imm.Index) - targets.first
			if calleeLocal >= 0 && calleeLocal < len(targets.data.slots) {
				slot := targets.data.slots[calleeLocal]
				if slot != 0 && targets.data.targets[(slot&^inlineTargetInvalid)-1].omitStandalone {
					targets.data.slots[localIdx] |= inlineTargetInvalid
					break
				}
			}
		}
	}
}

// inlineInLoopIsRegressive identifies a tiny stateless leaf whose native
// register-ABI call is cheaper than repeatedly materializing the inliner's
// synthetic local area in a caller loop. Keep the direct call in that case; it
// still benefits from the call-preserving leaf ABI in call.go. Bounded integer
// pairs instead retain private parameters or forward read-only caller locals.
func (t *inlineTarget) inlineInLoopIsRegressive() bool {
	return int(t.localTypeEnd-t.typeStart) == t.paramCount() && !t.touchesMem && !t.touchesGlob && !t.hasCtrl && !t.integerPairLeaf() && !t.tupleControl && !t.scalarLeaf
}

// readonlyIntegerScalarBody permits scalar loop inlining for a bounded,
// nontrapping scalar (int/float) body whose parameter reads can use the
// caller's existing homes without frame-slot binding.
func readonlyIntegerScalarBody(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	if len(body) > 48 {
		return false
	}
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		pure := op == 0x01 || op == 0x0b || op == 0x1a || op == 0x1b || op == 0x20 ||
			op >= 0x41 && op <= 0x44 ||
			op >= 0x45 && op <= 0x66 ||
			op >= 0x67 && op <= 0xa6 && !(op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82) ||
			op == 0xa7 || op >= 0xac && op <= 0xc4
		if err != nil || !pure || classifier.ClassifyInto(r, op, &imm) != nil {
			return false
		}
	}
	return true
}

// integerPairLeaf is a bounded, parameter-only integer tuple helper. Inline
// targets already have integer register-ABI signatures and no ordinary calls.
// Its private parameters can use otherwise idle caller pins instead of forcing
// every argument and returned local reference through the frame in a loop.
func (t *inlineTarget) integerPairLeaf() bool {
	return t.pairLeaf
}

// inlineCall splices target t's body at the current call site: it binds the p
// argument operands into the callee's param locals, zeroes the callee's declared
// locals, runs the body with localBase set (remapping the callee's locals onto
// the reserved region), then decouples results when raw declared-local zeroing
// could overwrite their sources. Small parameter-only pairs retain pure result trees;
// their next parameter binding preserves outstanding reads through setLocal.
// A straight-line callee runs on the frameless path; a control-flow callee runs
// under a synthetic boundary frame (inlineBodyCtrl).
func (f *fn) inlineCall(t *inlineTarget, caller *wasm.Reader) error {
	f.stats.call(callKindInline)
	start := f.a.Len()
	storeLocals := tupleStoreHint{locals: [2]int{-1, -1}}
	if t.tupleControl {
		storeLocals = f.inlineTupleStoreLocals(caller)
	}
	base := f.inlineBase[t.globalIdx]
	if t.recursive() {
		base += f.inlineDepth * int(t.localTypeEnd-t.typeStart)
	}
	if t.integerPairLeaf() || t.tupleControl || t.scalarLeaf {
		// Preserve trap order and the caller's source context before entering
		// the splice. Only pure arithmetic may remain deferred across it.
		f.materializePendingTraps()
	}
	resultHomes := f.coalesceInlineTupleResultHomes(t, storeLocals)
	defer resultHomes.restore(f)
	previousForward, previousForwardN := f.inlineForward, f.inlineForwardN
	if !f.forwardReadonlyIntegerParams(t) {
		f.bindInlineParams(t, base)
	}
	var prefix [8]storage
	prefixCount := 0
	if buildfeatures.TailCall != 0 {
		prefixCount = f.detachInlineTailPrefix(t, base, &prefix)
	}

	old := f.localBase
	oldTraceFunc, oldTraceBase, oldPC := f.traceFuncIdx, f.tracePCBase, f.wasmPC
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		previous := f.enterProfileInline()
		defer f.leaveProfileInline(previous)
	}
	f.localBase = base
	f.traceFuncIdx, f.tracePCBase = uint32(t.globalIdx), t.localDeclBytes
	oldInlineDepth := f.inlineDepth
	f.localConstMask = 0
	f.inlineDepth++
	var err error
	storesAssigned := false
	if t.hasCtrl {
		var selected bool
		selected, storesAssigned, err = f.inlineTupleSelectionBody(t, storeLocals, caller)
		if !selected && err == nil {
			err = f.inlineBodyCtrl(t)
		}
	} else {
		err = f.inlineBody(t.body)
	}
	if err == nil && (t.integerPairLeaf() || t.tupleControl || t.scalarLeaf) {
		// A dropped tuple member must still trap, at the callee's call site.
		f.materializePendingTraps()
	}
	f.inlineForward, f.inlineForwardN = previousForward, previousForwardN
	f.localBase = old
	f.localConstMask = 0
	f.inlineDepth = oldInlineDepth
	f.traceFuncIdx, f.tracePCBase, f.wasmPC = oldTraceFunc, oldTraceBase, oldPC
	if err != nil {
		return err
	}
	if !storesAssigned {
		if err := f.consumeInlineTupleStores(t, caller); err != nil {
			return err
		}
	}

	// The callee's results sit on the operand stack; a bare `local.get` result is a
	// lazy stLocalRef into a reserved slot, and a deferred result may read one. A
	// later splice of the same callee rebinds those slots, so realize any operand
	// still referencing the reserved region into a register/value now. (The control-
	// flow path already merged results into canonical slots, so this is a no-op there.)
	nLocals := int(t.localTypeEnd - t.typeStart)
	if !t.integerPairLeaf() {
		f.realizeInlineRange(base, base+nLocals)
	}
	// Parameter-only pair leaves have no raw declared-local zeroing. Every
	// future write to their private area goes through setLocal, whose
	// realizeLocalRefs preserves all outstanding references before rebinding.
	// Leave pure result trees deferred so the caller can consume them directly.
	if buildfeatures.TailCall != 0 && prefixCount != 0 {
		f.restoreInlineTailPrefix(t, prefix[:prefixCount])
	}
	f.stats.addInlineSiteBytes(f.a.Len() - start)
	return nil
}

// forwardReadonlyIntegerParams removes private copies only when every argument is
// a bare read of an original caller local, and the bounded callee cannot write
// any parameter. This remaps logical reads, never aliases local register homes.
func (f *fn) forwardReadonlyIntegerParams(t *inlineTarget) bool {
	if (!t.integerPairLeaf() && !t.scalarLeaf) || t.paramCount() == 0 || f.inlineDepth != 0 || len(f.intervalLast) != 0 || f.policy.CompactNative {
		return false
	}
	r := wasm.NewReader(t.body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil || !(op == 0x01 || op == 0x0b || op == 0x1a || op == 0x1b || op == 0x20 || op >= 0x41 && op <= 0xc4) || f.classifier.ClassifyInto(r, op, &imm) != nil {
			return false
		}
	}
	if t.paramCount() > len(f.inlineForward) {
		return false
	}
	var sources [8]uint32
	localTypes := f.inlineTargets.localTypes(t)
	e := f.s.back()
	for i := t.paramCount() - 1; i >= 0; i-- {
		if e == nil || e == f.s.head || e.elemKind() != ekValue || (e.st.kind != stLocalRef && e.st.kind != stLocalReg) ||
			int(e.st.aux) >= f.nLocals || e.st.typ != localTypes[i] || f.localType[e.st.aux] != localTypes[i] {
			return false
		}
		sources[i] = e.st.aux
		e = f.s.prev(e)
	}
	for range t.paramCount() {
		f.erase(f.s.back())
	}
	f.inlineForward, f.inlineForwardN = sources, uint32(t.paramCount())
	if t.scalarLeaf {
		f.stats.peepN("inline-integer-scalar-param-forward", t.paramCount())
	} else {
		f.stats.peepN("inline-integer-pair-param-forward", t.paramCount())
	}
	return true
}

// bindInlineParams binds the p argument operands into the callee's param locals
// and zero-initializes its declared locals (wasm zero-init, re-done each splice
// so a call in a loop or a second site always starts from zero). Each declared
// local is cleared across its full slot width (a v128 local clears both halves).
func (f *fn) bindInlineParams(t *inlineTarget, base int) {
	nLocals := int(t.localTypeEnd - t.typeStart)
	params := t.paramCount()
	// The p args are the top operands (deepest = param 0). Pop each into its param
	// local. setLocal takes the absolute index even inside an outer splice.
	for i := params - 1; i >= 0; i-- {
		f.setLocal(nil, base+i, false)
		if _, _, pinned := f.pinReg(base + i); pinned {
			f.locals[base+i].state = lsReg
		}
	}
	if t.tailLoop() {
		f.zeroTailInlineLocals(t, base)
		return
	}
	if nLocals > params {
		z := regNone
		// arm64: zero a register via MOVZ #0 (no flag side-effect, unlike x86's
		// xor-self). f.st64 hides the scaled-offset encodability fallback for the
		// frame store (§6.1: never call the raw Store64, which returns ok bool).
		localTypes := f.inlineTargets.localTypes(t)
		for i := params; i < nLocals; i++ {
			if pr, isFloat, pinned := f.pinReg(base + i); pinned && !isFloat {
				f.a.MovImm64(pr, 0)
				f.locals[base+i].state = lsReg
				f.setFactsForLocal(base+i, 0)
				continue
			}
			if z == regNone {
				z = f.allocReg(0)
				f.a.MovImm64(z, 0)
			}
			for s := 0; s < localTypes[i].stackSlots(); s++ {
				f.st64(SP, f.localOff(base+i)+int32(8*s), z)
			}
			f.locals[base+i].state = lsMem
		}
		if z != regNone {
			f.release(z)
		}
	}
}

// inlineBodyCtrl splices a control-flow callee: it pushes a synthetic block frame
// standing in for the callee's function boundary (0 params — the args were bound
// to locals — with the callee's result types), runs the body through the normal
// opcode driver until that frame's terminating `end` pops it, and routes the
// callee's `return` to that frame. The callee's own blocks/loops/ifs and its
// result merge are lowered by the existing control-flow machinery.
func (f *fn) inlineBodyCtrl(t *inlineTarget) error {
	minCtrl := len(f.ctrl)
	resultTypes := f.inlineTargets.resultTypes(t)
	rN := len(resultTypes)
	fr := ctrlFrame{
		kind:        cfBlock,
		resultN:     rN,
		branchN:     uint32(rN),
		types:       resultTypes,
		res0:        t.res0,
		controlSite: -1,
		height:      f.depth(),
	}
	fr.set(ctrlRegMerge1, f.regMerge && rN == 1 && t.res0 != mtNone && t.res0 != mtV128)
	if f.inlineTupleFallsThrough(t) {
		fr.controlSite = inlineTupleFallthroughSite
		f.stats.peep("inline-tuple-fallthrough")
	}
	var prefix inlineReadonlyPrefix
	if fr.isInlineTupleFallthrough() {
		prefix = f.detachInlineReadonlyPrefix()
		fr.height = f.depth()
	}
	defer f.restoreInlineReadonlyPrefix(prefix)
	f.setFrameBaseTypes(&fr, f.currentLogicalTypes())
	f.captureGCFrameShape(&fr)
	f.flush()
	f.pushCtrl(&fr)

	prevRet := f.inlineRetFrame
	f.inlineRetFrame = len(f.ctrl) - 1
	oldTail := f.inlineTailLoopFrame
	limit := minCtrl
	if t.tailLoop() {
		previousVersions, previousPredicates := f.inlineWriteVersions, f.inlineNonzeroPredicates
		clear(f.inlineWriteVersions[:])
		clear(f.inlineNonzeroPredicates[:])
		defer func() { f.inlineWriteVersions = previousVersions; f.inlineNonzeroPredicates = previousPredicates }()
		if done, err := f.tryInlineRotatingTail(t); done || err != nil {
			f.inlineTailLoopFrame = oldTail
			f.inlineRetFrame = prevRet
			return err
		}
		typ := byte(0x40)
		if t.res0 == mtI32 {
			typ = 0x7f
		}
		if t.res0 == mtI64 {
			typ = 0x7e
		}
		if err := f.opBlock(wasm.NewReader([]byte{typ}), 0x03); err != nil {
			return err
		}
		f.ctrl[len(f.ctrl)-1].set(ctrlLoopCallFree, true)
		f.inlineTailLoopFrame = len(f.ctrl)
		limit++
		f.hasLoop = true
		if f.sc != nil {
			f.sc.directPreparedBounded = false
		}
	}
	err := f.bodyLoop(wasm.NewReader(t.body), limit)
	if err == nil && t.tailLoop() {
		err = f.opEnd(wasm.NewReader(nil))
	}
	f.inlineTailLoopFrame = oldTail
	f.inlineRetFrame = prevRet
	return err
}

// inlineBody runs a straight-line callee body's opcodes on the current operand
// stack (with localBase already set), stopping at the terminating `end`. The
// callee is a leaf with no control flow, so every opcode is a plain (non-control)
// op that emitPlain lowers; results are left on the operand stack.
func (f *fn) inlineBody(body []byte) error {
	r := wasm.NewReader(body)
	for {
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		op, err := r.Byte()
		if err != nil {
			return err
		}
		switch op {
		case 0x0b: // terminating end: results are on the stack
			return nil
		case 0x01: // nop — the driver's body() handles this outside emitPlain
			continue
		}
		var previous profileOrigin
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			previous = f.enterProfileInstruction()
		}
		err = f.emitPlain(r, op)
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			f.switchProfileOrigin(previous)
		}
		if err != nil {
			return err
		}
	}
}

// realizeInlineRange forces any operand-stack entry that references a reserved
// inline local in [lo, hi) into a register/value, so it no longer depends on that
// slot's contents (mirrors realizeLocalRefs, over a range).
func (f *fn) realizeInlineRange(lo, hi int) {
	inRange := func(idx int) bool { return idx >= lo && idx < hi }
	for e := f.s.next(f.s.head); e != f.s.head; {
		next := f.s.next(e)
		switch {
		case e.elemKind() == ekValue && (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && inRange(e.st.index()):
			f.materializeByType(e)
		case e.elemKind() == ekValue && e.st.kind == stMemRef && (inRange(e.st.memBorrow()) || inRange(e.st.memAliasLocal())):
			f.materializeByType(e)
		case e.elemKind() == ekDeferred && subtreeRefsLocalRange(f.s, e, lo, hi):
			f.condense(e, regNone)
		}
		e = next
	}
}

// subtreeRefsLocalRange reports whether the valent block rooted at e reads any
// local in [lo, hi).
func subtreeRefsLocalRange(s *stack, e *elem, lo, hi int) bool {
	if e == nil {
		return false
	}
	if e.elemKind() == ekValue {
		return (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.index() >= lo && e.st.index() < hi
	}
	if e.elemKind() == ekDeferred {
		return subtreeRefsLocalRange(s, s.arg0(e), lo, hi) || subtreeRefsLocalRange(s, s.arg1(e), lo, hi)
	}
	return false
}

func proveTailLoopInlineCandidate(m *wasm.Module, ft *wasm.CompType, index int, policy CodegenPolicy) bool {
	proof := fn{m: m, ft: ft, traceFuncIdx: uint32(index + m.ImportedFuncCount()), policy: policy, classifier: wasm.NewModuleInstructionClassifier(m, true)}
	return proof.onlySelfTailTransfers(m.Code[index].BodyBytes)
}
func (f *fn) zeroTailInlineLocals(t *inlineTarget, base int) {
	for i := t.paramCount(); i < int(t.localTypeEnd-t.typeStart); i++ {
		if t.tailZeroMask&(1<<i) == 0 {
			f.stats.peep("tail-inline-zero-elide")
			continue
		}
		f.pushValue(storage{kind: stConst, typ: f.localType[base+i], cval: 0})
		f.setLocal(nil, base+i, false)
	}
}

func (f *fn) branchToInlineTailLoop(index int) {
	frame := &f.ctrl[index]
	f.convergeBranchLocals(frame)
	depth := f.depth()
	f.flush()
	f.moveBranchValues(frame, depth, frame.branchArity())
	f.restoreBranchHandlers(index)
	if !f.threadSelfTailEntryTest(frame.controlSite) {
		f.branchJump(frame)
	}
}
