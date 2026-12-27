// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"fmt"
	"os"
	"sort"
	"strconv"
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

// inlineMaxBodyBytes is the default encoded-body-size ceiling for a candidate
// (a proxy for how much code each inline site adds). Control-flow callees are
// larger than the tiny straight-line accessors, so this is generous; tune via
// WAGO_INLINE_MAXBYTES.
const inlineMaxBodyBytes = 160

// Tiny leaves are cheaper to splice than to call even when several callers use
// them. Count decoded instructions so a long immediate does not make a trivial
// helper look complex. The byte limit remains a secondary code-growth bound.
const (
	inlineTinyLeafMaxInstructions = 5
	inlineTinyLeafMaxBodyBytes    = 32
)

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

var inlineDeadBodyEnabled = true

var inlineMaxBytes = func() int {
	if v := os.Getenv("WAGO_INLINE_MAXBYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return inlineMaxBodyBytes
}()

var compactInlineMaxBytesOverride = func() int {
	if v := os.Getenv("WAGO_COMPACT_INLINE_MAXBYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 255 {
			return n
		}
	}
	return -1
}()

func compactInlineBodyLimit(policy CodegenPolicy) int {
	if compactInlineMaxBytesOverride >= 0 {
		return compactInlineMaxBytesOverride
	}
	return int(policy.MaxCompactInlineBodyBytes)
}

// inlineFacts are the per-function facts the candidacy decision needs.
type inlineFacts struct {
	bodyBytes        int      // encoded body size (proxy for inlined code growth)
	calleeCount      int      // number of direct `call` instructions in the body
	callees          []uint32 // direct call target func indices (global indexing)
	hasControlCall   bool     // call_indirect / return_call* / call_ref (inline blocker)
	hasLoop          bool
	hasControlFlow   bool // any block/loop/if/else/br*/return/unreachable
	moduleEH         bool // requires caller EH frame planning, so cannot yet inline
	touchesMem       bool // any linear-memory op (load/store/size/grow/bulk)
	touchesGlobal    bool // any global.get/global.set
	params           int
	results          int
	declaredLocals   int
	callSites        int
	instructions     int  // decoded instructions, excluding the final end
	collectCallees   bool // report scan retains direct target indices
	regABIIntOnly    bool // signature fits the int-only register ABI
	tinyLeafABI      bool // signature fits the general register ABI
	boundedTupleLoop bool // small pure integer tuple leaf with bounded control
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
			info.Candidate, info.Reason = true, fmt.Sprintf("one-level self-recursive, %dB, %d site(s)", facts[i].bodyBytes, callSites[globalIdx])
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
// reason. This is what the Phase-2 transform keys off: a call to a class member
// can be spliced wherever it appears.
// inlineOK is the boolean verdict of inlineClass without building a reason
// string. The compile hot path (buildInlineTargets) runs this for every function
// and discards the reason, so it must not allocate; inlineClass adds the reason
// only for the opt-in stats report.
func inlineOK(f inlineFacts, policy CodegenPolicy) bool {
	switch {
	case f.moduleEH:
		return false
	case policy.CompactNative:
		return compactInlineOK(f, policy)
	case f.hasControlCall:
		return false
	case f.calleeCount > 0:
		return false
	case !f.regABIIntOnly && !f.tinyLeafABI:
		return false
	case !f.regABIIntOnly && !tinyLeafInlineOK(f):
		return false
	case f.hasLoop && !f.inlineTupleLoop(policy):
		return false
	case f.bodyBytes > inlineMaxBytes:
		return false
	default:
		return true
	}
}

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
	case !f.regABIIntOnly && !f.tinyLeafABI:
		return false, "signature not register-ABI compatible"
	case !f.regABIIntOnly && !tinyLeafInlineOK(f):
		return false, "non-integer leaf exceeds tiny straight-line class"
	case f.hasLoop && !f.inlineTupleLoop(policy):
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
	if f.moduleEH || f.hasControlCall || f.calleeCount != 0 || !f.straightLine() ||
		f.bodyBytes > compactInlineBodyLimit(policy) || f.declaredLocals != 0 {
		return false
	}
	if !f.regABIIntOnly && tinyLeafInlineOK(f) {
		return true
	}
	return f.callSites == 1 && f.params <= 1 && f.results <= 1 &&
		!f.touchesMem && !f.touchesGlobal && f.regABIIntOnly
}

func tinyLeafInlineOK(f inlineFacts) bool {
	return f.tinyLeafABI && f.instructions <= inlineTinyLeafMaxInstructions &&
		f.bodyBytes <= inlineTinyLeafMaxBodyBytes && f.straightLine() &&
		f.declaredLocals == 0 &&
		f.calleeCount == 0 && !f.hasControlCall
}

func tinyLeafInlineSignature(ft *wasm.CompType) bool {
	return sigFitsGeneralRegABI(ft)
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
	f := inlineFacts{collectCallees: true}
	if ft, ok := m.LocalFuncType(localIdx); ok {
		f.params = len(ft.Params)
		f.results = len(ft.Results)
		f.regABIIntOnly = sigFitsRegABI(ft) && sigIsIntOnly(ft)
		f.tinyLeafABI = tinyLeafInlineSignature(ft)
	}
	for _, run := range fn.Locals.Runs {
		f.declaredLocals += int(run.Count)
	}
	if len(fn.BodyBytes) != 0 {
		if err := scanInlineFactsBytesWithClassifier(fn.BodyBytes, &f, classifier); err != nil {
			return f, err
		}
		f.boundedTupleLoop = boundedIntegerTupleLoopBody(fn, f, classifier)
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
	r := wasm.ReaderFrom(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return err
		}
		if kind, ok := wasm.ImmediateFreeInstructionKind(op); ok {
			f.instructions++
			f.hasControlFlow = f.hasControlFlow || shared.InstructionNeedsInlineBoundary(op, kind)
			f.moduleEH = f.moduleEH || shared.InstructionNeedsEHFrame(op, kind)
			continue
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
		if err := classifier.ClassifyInto(&r, op, &imm); err != nil {
			return err
		}
		if op != 0x0b {
			f.instructions++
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
			if f.collectCallees {
				f.callees = append(f.callees, imm.Index)
			}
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
		f.instructions++
		if shared.InstructionNeedsInlineBoundary(0, in.Kind) {
			f.hasControlFlow = true
		}
		if shared.InstructionNeedsEHFrame(0, in.Kind) {
			f.moduleEH = true
		}
		switch in.Kind {
		case wasm.InstrCall:
			f.calleeCount++
			if f.collectCallees {
				f.callees = append(f.callees, in.Index)
			}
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

// recursiveInlineEnabled admits one deliberately narrow non-leaf class: a
// small, numeric, single-function module whose direct calls can only target
// itself. Each call site is expanded one level; calls encountered while lowering
// that expansion remain native calls, which bounds code growth and compile work.
var recursiveInlineEnabled = true

// envDefaultOn parses a default-on (opt-out) boolean knob: empty/unset means
// enabled; 0/false/off/no disables it.
func envDefaultOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// inlineTarget is a small callee that will be spliced at its call sites.
type inlineTarget struct {
	body           []byte // the callee's expression bytecode (ends in the terminating `end`)
	globalIdx      int    // global function index (what a `call` immediate names)
	localDeclBytes uint32
	typeStart      uint32
	localTypeEnd   uint32
	resultTypeEnd  uint32
	params         uint32 // low 16 bits: param count; high bits: flags and tail zero mask
	res0           machineType
	touchesMem     bool // the body has a linear-memory op (drives the caller's guard-page pin exclusion)
	hasCtrl        bool // the body has control flow → splice through a synthetic boundary frame
	omitStandalone bool // module layout may omit this unreachable standalone body
}

const (
	inlineI32AddConstFlag  = uint32(1 << 31)
	inlineRecursiveFlag    = uint32(1 << 30)
	inlineI32AddParamsFlag = uint32(1 << 29)
	inlineTupleLoopFlag    = uint32(1 << 28)
	inlineTupleSelectFlag  = uint32(1 << 27)
	inlineTailLoopFlag     = uint32(1 << 26)
	inlineMakesCallsFlag   = uint32(1 << 25)
	inlineGCParamsFlag     = uint32(1 << 24)
	// Register-ABI candidates have at most eight integer parameters. Keep a
	// separate byte for tail initialization without growing every target record.
	inlineTailZeroShift = 16
	inlineParamMask     = (1 << inlineTailZeroShift) - 1
)

func (t *inlineTarget) makesPhysicalCalls() bool { return t.params&inlineMakesCallsFlag != 0 }
func (t *inlineTarget) hasGCParam() bool         { return t.params&inlineGCParamsFlag != 0 }
func (t *inlineTarget) gcParamMask() uint16 {
	if !t.hasGCParam() {
		return 0
	}
	return uint16(t.localDeclBytes >> 16)
}
func (t *inlineTarget) localDeclByteCount() uint32 {
	if !t.hasGCParam() {
		return t.localDeclBytes
	}
	return t.localDeclBytes & uint32(^uint16(0))
}

var tailLoopInlineEnabled = true

func (t *inlineTarget) tailLoop() bool {
	return buildfeatures.TailCall != 0 && t.params&inlineTailLoopFlag != 0
}
func (t *inlineTarget) tailZeroMask() uint8 { return uint8(t.params >> inlineTailZeroShift) }

func (t *inlineTarget) isI32AddConst() bool    { return t.params&inlineI32AddConstFlag != 0 }
func (t *inlineTarget) isI32AddParams() bool   { return t.params&inlineI32AddParamsFlag != 0 }
func (t *inlineTarget) i32AddImmediate() int32 { return int32(t.localDeclBytes) }
func (t *inlineTarget) tupleSelect() bool      { return t.params&inlineTupleSelectFlag != 0 }
func (t *inlineTarget) tupleLoop() bool        { return t.params&inlineTupleLoopFlag != 0 }
func (t *inlineTarget) recursive() bool        { return t.params&inlineRecursiveFlag != 0 }
func (t *inlineTarget) paramCount() int        { return int(t.params & inlineParamMask) }

// inlineTargetData keeps the dense local-function lookup separate from the
// pointer-rich records for admitted callees. Most modules have many functions
// but few inline targets, so one 32-bit slot per function is materially smaller
// than one target (and four slice headers) per function.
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

func (ts inlineTargetTable) target(globalIdx int) *inlineTarget {
	localIdx := globalIdx - ts.first
	if ts.data == nil || localIdx < 0 || localIdx >= len(ts.data.slots) {
		return nil
	}
	slot := ts.data.slots[localIdx]
	if slot == 0 || slot&inlineTargetInvalid != 0 {
		return nil
	}
	return &ts.data.targets[slot-1]
}

func (ts inlineTargetTable) empty() bool { return ts.data == nil || len(ts.data.targets) == 0 }

func (ts inlineTargetTable) localTypes(t *inlineTarget) []machineType {
	return ts.data.types[t.typeStart:t.localTypeEnd:t.localTypeEnd]
}

func (ts inlineTargetTable) resultTypes(t *inlineTarget) []machineType {
	return ts.data.types[t.localTypeEnd:t.resultTypeEnd:t.resultTypeEnd]
}

func (ts inlineTargetTable) omitStandaloneBody(localIdx int, hostAdapter bool) bool {
	if !inlineDeadBodyEnabled || hostAdapter {
		return false
	}
	t := ts.target(ts.first + localIdx)
	return t != nil && t.omitStandalone
}

// buildInlineTargets builds the inline directory from hints and bounded callee
// proofs. Retain the decisions in the directory slots so sizing and
// construction share one admission analysis.
func inlineBodyContainsUnreachable(body []byte, classifier wasm.ModuleInstructionClassifier) bool {
	r := wasm.NewReader(body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return true
		}
		if op == 0x00 {
			return true
		}
		if err := classifier.ClassifyInto(r, op, &imm); err != nil {
			return true
		}
	}
	return false
}

func buildInlineTargets(m *wasm.Module, allHints []funcHints, policy CodegenPolicy, tailLoops ...bool) inlineTargetTable {
	allowTail := buildfeatures.TailCall != 0 && len(tailLoops) > 0 && tailLoops[0]
	forbidUnreachable := len(tailLoops) > 1 && tailLoops[1]
	if !policy.EnabledOption(optInline) {
		return inlineTargetTable{}
	}
	hasCall := false
	for i := range allHints {
		if allHints[i].flags.has(hintHasCall) {
			hasCall = true
			break
		}
	}
	if !hasCall {
		return inlineTargetTable{}
	}
	importedFuncs := m.ImportedFuncCount()
	if uint64(len(m.Code)) > uint64(^uint32(0)) {
		return inlineTargetTable{}
	}
	const (
		admitted = 1 << iota
		tupleLoop
		tailLoop
		recursive
		touchesMemory
		hasControl
	)
	var slots []uint32
	candidateCount, typeCount := 0, 0
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	for i := range m.Code {
		ft, facts, ok := inlineTargetFacts(m, allHints, i, policy, classifier, allowTail)
		if !ok {
			continue
		}
		if forbidUnreachable && inlineBodyContainsUnreachable(m.Code[i].BodyBytes, classifier) {
			continue
		}
		candidateCount++
		add := int(allHints[i].localCount) + len(ft.Results)
		if add < 0 || typeCount > int(^uint32(0))-add {
			// Inlining is optional. Fall back to direct calls instead of retaining a
			// sidecar whose compact 32-bit ranges cannot represent this module.
			return inlineTargetTable{}
		}
		typeCount += add
		flags := uint32(admitted)
		if facts.inlineTupleLoop(policy) {
			flags |= tupleLoop
		}
		if allowTail && tailLoopInlineCandidate(m, allHints, i, policy) {
			flags |= tailLoop | hasControl
		}
		if recursiveInlineCandidate(m, allHints, i, facts, policy) {
			flags |= recursive
		}
		if facts.touchesMem {
			flags |= touchesMemory
		}
		if facts.hasControlFlow {
			flags |= hasControl
		}
		if slots == nil {
			slots = make([]uint32, len(m.Code))
		}
		slots[i] = flags
	}
	if candidateCount == 0 || candidateCount >= int(inlineTargetInvalid) {
		return inlineTargetTable{}
	}
	data := &inlineTargetData{
		slots:   slots,
		targets: make([]inlineTarget, 0, candidateCount),
		types:   make([]machineType, 0, typeCount),
	}
	targets := inlineTargetTable{first: importedFuncs, data: data, classifier: classifier}
	for i, flags := range slots {
		if flags == 0 {
			continue
		}
		ft, _ := m.LocalFuncType(i)
		h := allHints[i]
		localStart := len(data.types)
		for _, p := range ft.Params {
			data.types = append(data.types, mtOf(p))
		}
		for _, run := range m.Code[i].Locals.Runs {
			for k := 0; k < int(run.Count); k++ {
				data.types = append(data.types, mtOf(run.Type))
			}
		}
		localEnd := len(data.types)
		for _, result := range ft.Results {
			data.types = append(data.types, mtOf(result))
		}
		resultEnd := len(data.types)
		res0 := mtNone
		if len(ft.Results) > 0 {
			res0 = data.types[localEnd]
		}
		addConst, addImmediate := inlineI32AddConst(m.Code[i].BodyBytes, ft)
		localDeclBytes := m.Code[i].LocalDeclBytes
		paramCount := len(ft.Params)
		noDeclaredLocals := int(h.localCount) == paramCount
		params := uint32(paramCount)
		if flags&tupleLoop != 0 {
			params |= inlineTupleLoopFlag
		}
		if !policy.CompactNative && !profileEnabled && policy.EnabledOption(optTupleIfSelect) && noDeclaredLocals &&
			paramCount <= 4 && integerTupleSelectTarget(m, m.Code[i], ft) {
			params |= inlineTupleSelectFlag
		}
		if buildfeatures.TailCall != 0 && flags&tailLoop != 0 {
			params |= inlineTailLoopFlag
			params |= uint32(tailInlineZeroMask(m.Code[i].BodyBytes, paramCount, int(h.localCount), targets.classifier)) << inlineTailZeroShift
		}
		if addConst {
			params |= inlineI32AddConstFlag
			localDeclBytes = uint32(addImmediate)
		} else if noDeclaredLocals && inlineI32AddParams(m.Code[i].BodyBytes, ft) {
			params |= inlineI32AddParamsFlag
		}
		if flags&recursive != 0 {
			params |= inlineRecursiveFlag
		}
		// Selected tail transfers become local jumps and make no physical calls.
		if h.flags.has(hintHasCall) && params&inlineTailLoopFlag == 0 {
			params |= inlineMakesCallsFlag
		}
		var gcParamMask uint16
		for i, typ := range ft.Params {
			if typ.Kind() == wasm.ValRef {
				gcParamMask |= uint16(1) << uint(i)
			}
		}
		if gcParamMask != 0 {
			params |= inlineGCParamsFlag
			localDeclBytes |= uint32(gcParamMask) << 16
		}
		data.targets = append(data.targets, inlineTarget{
			body:           m.Code[i].BodyBytes,
			globalIdx:      importedFuncs + i,
			localDeclBytes: localDeclBytes,
			typeStart:      uint32(localStart),
			localTypeEnd:   uint32(localEnd),
			resultTypeEnd:  uint32(resultEnd),
			params:         params,
			res0:           res0,
			touchesMem:     flags&touchesMemory != 0,
			hasCtrl:        flags&hasControl != 0,
			omitStandalone: policy.CompactNative &&
				h.inlineCallSiteCount() == 1 && !h.tailWrapperRequired() && !h.calledInLoop(),
		})
		data.slots[i] = uint32(len(data.targets))
	}
	if policy.CompactNative {
		pruneNestedSizeInlineTargets(m, &targets)
	}
	return targets
}

// buildInlineTargetsForBatch mirrors buildInlineTargets over a lazy batch
// (plus previously-compiled batch callees in candidates) in O(len(candidates))
// time while preserving standalone bodies for future batches.
func buildInlineTargetsForBatch(m *wasm.Module, allHints []funcHints, batch, candidates []int, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, allowTail bool) inlineTargetTable {
	if !policy.EnabledOption(optInline) || len(batch) == 0 || len(candidates) == 0 {
		return inlineTargetTable{}
	}
	hasCall := false
	for _, i := range batch {
		if allHints[i].flags.has(hintHasCall) {
			hasCall = true
			break
		}
	}
	if !hasCall {
		return inlineTargetTable{}
	}
	importedFuncs := m.ImportedFuncCount()
	if uint64(len(m.Code)) > uint64(^uint32(0)) {
		return inlineTargetTable{}
	}
	const (
		admitted = 1 << iota
		tupleLoop
		tailLoop
		recursive
		touchesMemory
		hasControl
	)
	var slots []uint32
	candidateCount, typeCount := 0, 0
	for _, i := range candidates {
		ft, facts, ok := inlineTargetFacts(m, allHints, i, policy, classifier, allowTail)
		if !ok {
			continue
		}
		candidateCount++
		add := int(allHints[i].localCount) + len(ft.Results)
		if add < 0 || typeCount > int(^uint32(0))-add {
			return inlineTargetTable{}
		}
		typeCount += add
		flags := uint32(admitted)
		if facts.inlineTupleLoop(policy) {
			flags |= tupleLoop
		}
		if allowTail && tailLoopInlineCandidate(m, allHints, i, policy) {
			flags |= tailLoop | hasControl
		}
		if recursiveInlineCandidate(m, allHints, i, facts, policy) {
			flags |= recursive
		}
		if facts.touchesMem {
			flags |= touchesMemory
		}
		if facts.hasControlFlow {
			flags |= hasControl
		}
		if slots == nil {
			slots = make([]uint32, len(m.Code))
		}
		slots[i] = flags
	}
	if candidateCount == 0 || candidateCount >= int(inlineTargetInvalid) {
		return inlineTargetTable{}
	}
	data := &inlineTargetData{
		slots:   slots,
		targets: make([]inlineTarget, 0, candidateCount),
		types:   make([]machineType, 0, typeCount),
	}
	targets := inlineTargetTable{first: importedFuncs, data: data, classifier: classifier}
	for _, i := range candidates {
		flags := slots[i]
		if flags == 0 {
			continue
		}
		ft, _ := m.LocalFuncType(i)
		h := allHints[i]
		localStart := len(data.types)
		for _, p := range ft.Params {
			data.types = append(data.types, mtOf(p))
		}
		for _, run := range m.Code[i].Locals.Runs {
			for k := 0; k < int(run.Count); k++ {
				data.types = append(data.types, mtOf(run.Type))
			}
		}
		localEnd := len(data.types)
		for _, result := range ft.Results {
			data.types = append(data.types, mtOf(result))
		}
		resultEnd := len(data.types)
		res0 := mtNone
		if len(ft.Results) > 0 {
			res0 = data.types[localEnd]
		}
		addConst, addImmediate := inlineI32AddConst(m.Code[i].BodyBytes, ft)
		localDeclBytes := m.Code[i].LocalDeclBytes
		paramCount := len(ft.Params)
		noDeclaredLocals := int(h.localCount) == paramCount
		params := uint32(paramCount)
		if flags&tupleLoop != 0 {
			params |= inlineTupleLoopFlag
		}
		if !policy.CompactNative && !profileEnabled && policy.EnabledOption(optTupleIfSelect) && noDeclaredLocals &&
			paramCount <= 4 && integerTupleSelectTarget(m, m.Code[i], ft) {
			params |= inlineTupleSelectFlag
		}
		if buildfeatures.TailCall != 0 && flags&tailLoop != 0 {
			params |= inlineTailLoopFlag
			params |= uint32(tailInlineZeroMask(m.Code[i].BodyBytes, paramCount, int(h.localCount), targets.classifier)) << inlineTailZeroShift
		}
		if addConst {
			params |= inlineI32AddConstFlag
			localDeclBytes = uint32(addImmediate)
		} else if noDeclaredLocals && inlineI32AddParams(m.Code[i].BodyBytes, ft) {
			params |= inlineI32AddParamsFlag
		}
		if flags&recursive != 0 {
			params |= inlineRecursiveFlag
		}
		if h.flags.has(hintHasCall) && params&inlineTailLoopFlag == 0 {
			params |= inlineMakesCallsFlag
		}
		var gcParamMask uint16
		for pi, typ := range ft.Params {
			if typ.Kind() == wasm.ValRef {
				gcParamMask |= uint16(1) << uint(pi)
			}
		}
		if gcParamMask != 0 {
			params |= inlineGCParamsFlag
			localDeclBytes |= uint32(gcParamMask) << 16
		}
		data.targets = append(data.targets, inlineTarget{
			body:           m.Code[i].BodyBytes,
			globalIdx:      importedFuncs + i,
			localDeclBytes: localDeclBytes,
			typeStart:      uint32(localStart),
			localTypeEnd:   uint32(localEnd),
			resultTypeEnd:  uint32(resultEnd),
			params:         params,
			res0:           res0,
			touchesMem:     flags&touchesMemory != 0,
			hasCtrl:        flags&hasControl != 0,
			omitStandalone: false, // keep standalone bodies available for future lazy batches
		})
		data.slots[i] = uint32(len(data.targets))
	}
	return targets
}

func inlineI32AddParams(body []byte, ft *wasm.CompType) bool {
	if ft == nil || len(ft.Params) != 2 || ft.Params[0] != wasm.I32 || ft.Params[1] != wasm.I32 ||
		len(ft.Results) != 1 || ft.Results[0] != wasm.I32 {
		return false
	}
	r := wasm.ReaderFrom(body)
	for want := uint32(0); want < 2; want++ {
		op, err := r.Byte()
		if err != nil || op != 0x20 {
			return false
		}
		index, err := r.U32()
		if err != nil || index != want {
			return false
		}
	}
	add, err := r.Byte()
	if err != nil || add != 0x6a {
		return false
	}
	end, err := r.Byte()
	return err == nil && end == 0x0b && !r.HasNext()
}

func inlineI32AddConst(body []byte, ft *wasm.CompType) (bool, int32) {
	if ft == nil || len(ft.Params) != 1 || ft.Params[0] != wasm.I32 ||
		len(ft.Results) != 1 || ft.Results[0] != wasm.I32 {
		return false, 0
	}
	r := wasm.ReaderFrom(body)
	op, err := r.Byte()
	if err != nil || op != 0x20 {
		return false, 0
	}
	x, err := r.U32()
	if err != nil || x != 0 {
		return false, 0
	}
	op, err = r.Byte()
	if err != nil || op != 0x41 {
		return false, 0
	}
	c, err := r.I32()
	if err != nil {
		return false, 0
	}
	add, err := r.Byte()
	if err != nil || add != 0x6a {
		return false, 0
	}
	end, err := r.Byte()
	return err == nil && end == 0x0b && !r.HasNext(), c
}

func inlineTargetFacts(m *wasm.Module, allHints []funcHints, i int, policy CodegenPolicy, classifier wasm.ModuleInstructionClassifier, allowTail bool) (*wasm.CompType, inlineFacts, bool) {
	body := m.Code[i].BodyBytes
	if len(body) == 0 {
		return nil, inlineFacts{}, false
	}
	ft, ok := m.LocalFuncType(i)
	if !ok || ft == nil {
		return nil, inlineFacts{}, false
	}
	h := allHints[i]
	if h.flags.has(hintModuleEH) {
		return nil, inlineFacts{}, false
	}
	facts := inlineFacts{
		bodyBytes:      len(body),
		hasLoop:        h.flags.has(hintHasLoop),
		hasControlFlow: h.flags.has(hintHasControlFlow),
		touchesMem:     h.flags.has(hintTouchesMemory | hintUsesBulkMem),
		params:         len(ft.Params),
		results:        len(ft.Results),
		declaredLocals: int(h.localCount) - len(ft.Params),
		callSites:      int(h.inlineCallSiteCount()),
		regABIIntOnly:  sigFitsRegABI(ft) && sigIsIntOnly(ft),
		tinyLeafABI:    tinyLeafInlineSignature(ft),
	}
	scannedTiny := false
	if facts.tinyLeafABI && facts.bodyBytes <= inlineTinyLeafMaxBodyBytes {
		var scanned inlineFacts
		scanned.bodyBytes = facts.bodyBytes
		scanned.params = facts.params
		scanned.results = facts.results
		scanned.declaredLocals = facts.declaredLocals
		scanned.callSites = facts.callSites
		scanned.regABIIntOnly = facts.regABIIntOnly
		scanned.tinyLeafABI = true
		if err := scanInlineFactsBytesWithClassifier(body, &scanned, classifier); err != nil {
			return nil, inlineFacts{}, false
		}
		scannedTiny = true
		if facts.regABIIntOnly {
			// Preserve the existing integer hint policy. The general tiny class
			// needs only its decoded cost; replacing the other facts would change
			// established compact-mode admission outside this optimization.
			facts.instructions = scanned.instructions
		} else {
			facts = scanned
		}
	}
	if h.flags.has(hintHasCall) && (facts.regABIIntOnly || !scannedTiny) {
		facts.calleeCount = 1
	}
	facts.boundedTupleLoop = boundedIntegerTupleLoopBody(m.Code[i], facts, classifier)
	return ft, facts, inlineOK(facts, policy) || recursiveInlineCandidate(m, allHints, i, facts, policy) || buildfeatures.TailCall != 0 && allowTail && tailLoopInlineCandidate(m, allHints, i, policy)
}

func recursiveInlineCandidate(m *wasm.Module, allHints []funcHints, i int, facts inlineFacts, policy CodegenPolicy) bool {
	if !recursiveInlineEnabled || policy.CompactNative || len(m.Code) != 1 || m.ImportedFuncCount() != 0 || i != 0 {
		return false
	}
	h := allHints[i]
	return h.flags.has(hintCallsSelf) && !h.flags.has(hintHasLoop|hintTouchesMemory|hintUsesBulkMem|hintModuleEH) && !h.hasNonDirectCall() &&
		h.globalCount == 0 && facts.regABIIntOnly && facts.declaredLocals == 0 && facts.bodyBytes <= 64 && h.callRelocSiteCount() <= 2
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

// reserveInlineLocals scans the caller body for calls to inline targets and, for
// each distinct spliced callee, reserves its params+locals as fresh frame locals
// PAST f.nLocals (so the prologue's zeroDeclaredLocals — bounded by f.nLocals —
// never touches them; each splice binds/zeroes them itself). Records the base for
// callOp. Must run after assignPinnedLocals (which sizes f.locals): the reserved
// locals are appended unpinned. All splice sites of the same callee share one
// region — inlined bodies never overlap (a straight-line leaf fully completes
// before the next splice), so the region is safely reused.
func (f *fn) reserveInlineLocals(callees []*inlineTarget, targets inlineTargetTable) {
	if len(callees) == 0 {
		return
	}
	f.inlineTargets = targets
	if len(callees) <= maxRetainedInlineBases {
		clear(f.inlineBasePool)
		if f.inlineBasePool == nil {
			f.inlineBasePool = make(map[int]int, len(callees))
		}
		f.inlineBase = f.inlineBasePool
	} else {
		f.inlineBase = make(map[int]int, len(callees))
	}
	for _, t := range callees {
		if t.isI32AddConst() {
			continue
		}
		base := len(f.localType)
		localTypes := targets.localTypes(t)
		for _, lt := range localTypes {
			f.localType = append(f.localType, lt)
			f.localSlot = append(f.localSlot, uint32(8*f.nLocalSlots))
			f.nLocalSlots += lt.stackSlots()
			f.locals = append(f.locals, localDef{reg: regNone, typ: lt, state: lsMem})
		}
		if t.hasGCParam() {
			words := (len(f.localType) + 63) / 64
			if len(f.gcLocalTypes) < words {
				f.gcLocalTypes = append(f.gcLocalTypes, make([]uint64, words-len(f.gcLocalTypes))...)
			}
			gcParamMask := t.gcParamMask()
			for param := 0; param < t.paramCount(); param++ {
				if gcParamMask&(uint16(1)<<uint(param)) != 0 {
					index := base + param
					f.gcLocalTypes[index/64] |= uint64(1) << uint(index%64)
				}
			}
		}
		if t.tailLoop() && !f.makesCalls {
			pool := gpPinPool(nil, true, f.nParams, true, f.opt(optEntryArgPins))
			if len(callees) == 1 && f.inlineTailSpareR8() {
				// gpPinPool ends with the canonical block-merge home. Prefer an
				// otherwise unused fixed scratch before sacrificing register results.
				pool[len(pool)-1] = R8
				pool = append(pool, mergeReg)
			}
			for i := base; i < len(f.localType); i++ {
				for _, reg := range pool {
					if !f.reserved.has(reg) && !f.pinnedLocalMask.has(reg) {
						f.locals[i].reg = reg
						f.pinnedLocals = append(f.pinnedLocals, i)
						f.pinnedLocalMask = f.pinnedLocalMask.add(reg)
						if reg == R8 {
							f.stats.peep("inline-tail-spare-pin")
						}
						break
					}
				}
			}
			f.sc.pinnedLocals = f.pinnedLocals
		}
		f.inlineBase[t.globalIdx] = base
		f.pinInlineTupleLoopLocals(t, base)
	}
	if f.pinnedLocalMask.has(mergeReg) {
		f.regMerge = false
	}
}

// allCallsWillInline reports whether every call in the caller body is a direct
// call to an inline target — i.e. after splicing, the caller makes no native call
// at all. It mirrors callOp's decision exactly: a direct call is inlined iff its
// target is a non-nil inline target (amd64 inlines a target at every call site,
// with no per-site loop gate), and any indirect / return / call_ref never inlines.
// Requires at least one call (a genuinely call-free function is handled by the
// ordinary hints). Inline targets are call-free leaves (inlineClass), so a true
// result means the spliced body adds no call either.
func allCallsWillInline(caller *wasm.Func, targets inlineTargetTable, _ CodegenPolicy) bool {
	return buildInlineCallerPlan(caller, targets).allCallsInline
}

type inlineCallerPlan struct {
	callees        []*inlineTarget
	allCallsInline bool
}

// inlineCallerAccumulator is shared by the bytecode and cached-call traversals.
// It owns only target filtering and first-occurrence deduplication.
type inlineCallerAccumulator struct {
	smallSeen [inlineLinearSeenTargets]int
	seenN     int
	largeSeen map[int]struct{}
}

func (a *inlineCallerAccumulator) add(plan *inlineCallerPlan, target *inlineTarget) bool {
	if target == nil {
		return false
	}
	inline := !target.recursive() && !target.makesPhysicalCalls()
	if a.largeSeen != nil {
		if _, duplicate := a.largeSeen[target.globalIdx]; duplicate {
			return inline
		}
	} else {
		for _, global := range a.smallSeen[:a.seenN] {
			if global == target.globalIdx {
				return inline
			}
		}
	}
	if a.largeSeen != nil {
		a.largeSeen[target.globalIdx] = struct{}{}
	} else if a.seenN < len(a.smallSeen) {
		a.smallSeen[a.seenN] = target.globalIdx
		a.seenN++
	} else {
		a.largeSeen = make(map[int]struct{}, 2*len(a.smallSeen))
		for _, global := range a.smallSeen {
			a.largeSeen[global] = struct{}{}
		}
		a.largeSeen[target.globalIdx] = struct{}{}
	}
	plan.callees = append(plan.callees, target)
	return inline
}

// buildInlineCallerPlan finds the distinct splice targets and determines
// whether they replace every call in one body walk. Common immediate-free
// instructions bypass the module classifier because neither result depends on
// their decoded kind.
func buildInlineCallerPlan(caller *wasm.Func, targets inlineTargetTable) inlineCallerPlan {
	if targets.empty() || len(caller.BodyBytes) == 0 {
		return inlineCallerPlan{}
	}
	var plan inlineCallerPlan
	var accumulate inlineCallerAccumulator
	r := wasm.NewReader(caller.BodyBytes)
	var imm wasm.InstructionImmediate
	sawCall := false
	allInline := true
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return plan
		}
		if _, ok := wasm.ImmediateFreeInstructionKind(op); ok {
			continue
		}
		if op == 0x10 { // call
			idx, err := r.U32()
			if err != nil {
				return plan
			}
			sawCall = true
			if !accumulate.add(&plan, targets.target(int(idx))) {
				allInline = false
			}
			continue
		}
		switch op {
		case 0x05, 0x0b: // else, end
			continue
		case 0x12, 0x14, 0x15: // return_call, call_ref, return_call_ref
			if _, err := r.U32(); err != nil {
				return plan
			}
			sawCall = true
			allInline = false
			continue
		case 0x08, 0x0c, 0x0d, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0xd2, 0xd5, 0xd6:
			if _, err := r.U32(); err != nil {
				return plan
			}
			continue
		case 0x41:
			if _, err := r.I32(); err != nil {
				return plan
			}
			continue
		case 0x42:
			if _, err := r.I64(); err != nil {
				return plan
			}
			continue
		case 0x43:
			if _, err := r.Bytes(4); err != nil {
				return plan
			}
			continue
		case 0x44:
			if _, err := r.Bytes(8); err != nil {
				return plan
			}
			continue
		}
		if err := targets.classifier.ClassifyInto(r, op, &imm); err != nil {
			return plan
		}
		switch imm.Kind {
		case wasm.InstrReturnCall, wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect,
			wasm.InstrCallRef, wasm.InstrReturnCallRef:
			sawCall = true
			allInline = false
		}
	}
	plan.allCallsInline = sawCall && allInline
	return plan
}

// collectInlinedCallees scans the caller body once and returns the distinct
// inline targets it calls, in first-call order. Computed before frame setup so
// the caller's guard-page pin exclusion can be re-derived from the callees
// (whether any touches memory), and reused by reserveInlineLocals.
func collectInlinedCallees(caller *wasm.Func, targets inlineTargetTable) []*inlineTarget {
	return buildInlineCallerPlan(caller, targets).callees
}

// inlinePlanTouchesMemory reports whether any spliced callee touches linear
// memory — used to extend the caller's touchesMemory for the guard-page pin
// exclusion, since the spliced memory ops run in the caller's frame.
func inlinePlanTouchesMemory(callees []*inlineTarget) bool {
	for _, t := range callees {
		if t.touchesMem {
			return true
		}
	}
	return false
}

// inlineCall splices target t's body at the current call site: it binds the p
// argument operands into the callee's param locals, zeroes the callee's declared
// locals, runs the body with localBase set (remapping the callee's locals onto
// the reserved region), then decouples the results from the reserved slots so a
// later splice of the same callee cannot alias them. A straight-line callee runs
// on the cheap frameless path; a control-flow callee runs under a synthetic
// boundary frame (inlineBodyCtrl).
func (f *fn) inlineCall(t *inlineTarget, caller *wasm.Reader) error {
	stores := tupleStoreHint{locals: [2]int{-1, -1}}
	if t.tupleSelect() {
		stores = f.inlineTupleStoreLocals(caller)
	}
	f.stats.call(callKindInline)
	start := f.a.Len()
	if t.isI32AddParams() {
		right := f.s.back()
		left := f.s.prev(f.s.baseOfValentBlock(right))
		if right.isValue() && right.st.kind == stConst || left.isValue() && left.st.kind == stConst {
			if !f.s.treeReorderSafe(left) || !f.s.treeReorderSafe(right) {
				f.materializeTrapsBefore(f.s.head)
			}
			if profileEnabled && f.stats != nil && f.stats.RecordSources {
				previous := f.enterProfileInlineAdd(t)
				defer f.leaveProfileInlineAdd(previous)
			}
			f.pushBinOp(opAdd, mtI32)
			f.stats.peep("inline-i32-add-argument")
			f.stats.addInlineSiteBytes(f.a.Len() - start)
			return nil
		}
	}
	if t.isI32AddConst() {
		if !f.s.treeReorderSafe(f.s.back()) {
			f.materializeTrapsBefore(f.s.head)
		}
		if profileEnabled && f.stats != nil && f.stats.RecordSources {
			previous := f.enterProfileInlineAdd(t)
			defer f.leaveProfileInlineAdd(previous)
		}
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(t.i32AddImmediate())})
		f.pushBinOp(opAdd, mtI32)
		f.stats.peep("inline-i32-add-const")
		f.stats.addInlineSiteBytes(f.a.Len() - start)
		return nil
	}
	// Parameter binding pops arguments before the live prefix. The add-constant
	// fast path above only needs the walk when its argument can trap.
	f.materializeTrapsBefore(f.s.head)
	base := f.inlineBase[t.globalIdx]
	var constants *inlineTailConstants
	if buildfeatures.TailCall != 0 {
		constants = f.captureInlineTailConstants(t, base)
	}
	previousForward, previousForwardN := f.inlineForward, f.inlineForwardN
	if !f.forwardInlineParams(t) {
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
	f.traceFuncIdx, f.tracePCBase = uint32(t.globalIdx), t.localDeclByteCount()
	oldInlineDepth := f.inlineDepth
	oldLoopAlign32 := f.compactLoopAlign32
	if t.tupleLoop() && f.opt(optCompactLoopAlign32) {
		// The small callee keeps its loop fetch alignment when its caller is
		// too large for whole-function compact alignment.
		f.compactLoopAlign32 = true
	}
	f.localConstMask = 0
	f.inlineDepth++
	var err error
	storesConsumed := false
	if t.tupleSelect() {
		storesConsumed, err = f.inlineTupleSelectBody(t, stores)
	} else if t.hasCtrl {
		err = f.inlineBodyCtrl(t, constants)
	} else {
		err = f.inlineBody(t.body)
	}
	f.inlineForward, f.inlineForwardN = previousForward, previousForwardN
	f.localBase = old
	f.localConstMask = 0
	f.inlineDepth = oldInlineDepth
	f.compactLoopAlign32 = oldLoopAlign32
	f.traceFuncIdx, f.tracePCBase, f.wasmPC = oldTraceFunc, oldTraceBase, oldPC
	if err != nil {
		return err
	}

	// The callee's results sit on the operand stack; a bare `local.get` result is a
	// lazy stLocalRef into a reserved slot, and a deferred result may read one. A
	// later splice of the same callee rebinds those slots, so realize any operand
	// still referencing the reserved region into a register/value now. (The control-
	// flow path already merged results into canonical slots, so this is a no-op there.)
	nLocals := int(t.localTypeEnd - t.typeStart)
	f.realizeInlineRange(base, base+nLocals)
	if buildfeatures.TailCall != 0 && prefixCount != 0 {
		f.restoreInlineTailPrefix(t, prefix[:prefixCount])
	}
	if storesConsumed {
		if err := caller.JumpTo(stores.end); err != nil {
			return err
		}
	}
	f.stats.addInlineSiteBytes(f.a.Len() - start)
	return nil
}

func (f *fn) forwardInlineParams(t *inlineTarget) bool {
	return f.forwardIntegerParams(t) || f.forwardTinyReferenceParam(t)
}

func (f *fn) forwardTinyReferenceParam(t *inlineTarget) bool {
	if t.gcParamMask() != 1 || t.paramCount() != 1 || int(t.localTypeEnd-t.typeStart) != 1 ||
		f.inlineDepth != 0 || f.localBase != 0 || f.moduleEH ||
		len(f.customInstructions) != 0 || profileEnabled {
		return false
	}
	// Forward only read-only parameters. A callee write must target its own
	// private slot, while the caller's local retains its original value.
	if len(t.body) > inlineTinyLeafMaxBodyBytes {
		return false
	}
	r := wasm.ReaderFrom(t.body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil || f.classifier.ClassifyInto(&r, op, &imm) != nil ||
			(op == 0x21 || op == 0x22) && imm.Index == 0 {
			return false
		}
	}
	argument := f.s.back()
	if argument == nil || !argument.isValue() ||
		(argument.st.kind != stLocalRef && argument.st.kind != stLocalReg) ||
		int(argument.st.aux) >= f.nLocals || argument.st.typ != mtI64 {
		return false
	}
	f.inlineForward[0] = argument.st.aux
	f.inlineForwardN = 1
	f.erase(argument)
	f.stats.peep("inline-reference-param-forward")
	return true
}

// forwardIntegerParams keeps a bounded read-only integer helper on the
// caller's locals instead of copying its parameters into private frame slots.
// Only nontrapping integer bodies qualify, so result trees may remain deferred
// until a caller write materializes their original local reads.
func (f *fn) forwardIntegerParams(t *inlineTarget) bool {
	params := t.paramCount()
	if f.inlineDepth != 0 || f.localBase != 0 || len(f.intervalLast) != 0 || f.policy.CompactNative ||
		f.moduleEH || f.gcFrameRoots != nil || len(f.customInstructions) != 0 || profileEnabled || !f.pureIntegerParams(t) {
		return false
	}
	var sources [4]uint32
	localTypes := f.inlineTargets.localTypes(t)
	e := f.s.back()
	for i := params - 1; i >= 0; i-- {
		if e == nil || e == f.s.head || !e.isValue() || (e.st.kind != stLocalRef && e.st.kind != stLocalReg) ||
			int(e.st.aux) >= f.nLocals || e.st.typ != localTypes[i] || f.localType[e.st.aux] != localTypes[i] {
			return false
		}
		sources[i] = e.st.aux
		e = f.s.prev(e)
	}
	for range params {
		f.erase(f.s.back())
	}
	f.inlineForward, f.inlineForwardN = sources, uint32(params)
	stat := "inline-integer-pair-param-forward"
	if t.resultTypeEnd-t.localTypeEnd == 1 {
		stat = "inline-integer-scalar-param-forward"
	}
	for range params {
		f.stats.peep(stat)
	}
	return true
}

// pureIntegerParams proves a bounded parameter-only integer body has no traps,
// control flow, writes, helpers, or calls. Lookahead never changes its reader.
func (f *fn) pureIntegerParams(t *inlineTarget) bool {
	params := t.paramCount()
	if params == 0 || params > 4 || t.hasCtrl || t.touchesMem || t.recursive() ||
		int(t.localTypeEnd-t.typeStart) != params || t.resultTypeEnd-t.localTypeEnd < 1 || t.resultTypeEnd-t.localTypeEnd > 2 || len(t.body) > 16 {
		return false
	}
	for _, typ := range f.inlineTargets.localTypes(t) {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	for _, typ := range f.inlineTargets.resultTypes(t) {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	r := wasm.NewReader(t.body)
	var imm wasm.InstructionImmediate
	for r.HasNext() {
		op, err := r.Byte()
		pure := op == 0x01 || op == 0x0b || op == 0x1a || op == 0x1b || op == 0x20 ||
			op == 0x41 || op == 0x42 || op >= 0x45 && op <= 0x5a ||
			op >= 0x67 && op <= 0x8a && !(op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82) ||
			op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4
		if err != nil || !pure || f.classifier.ClassifyInto(r, op, &imm) != nil {
			return false
		}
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
	localTypes := f.inlineTargets.localTypes(t)
	// The p args are the top operands (deepest = param 0). Pop each into its param
	// local. setLocal takes the absolute index (localBase is still 0 here).
	for i := params - 1; i >= 0; i-- {
		f.setLocal(nil, base+i, false)
	}
	if t.tailLoop() {
		f.zeroTailInlineLocals(t, base)
		return
	}
	if nLocals > params {
		var initialized, loopInitialized uint64
		if !profileEnabled && !f.moduleEH && f.gcFrameRoots == nil && len(f.customInstructions) == 0 &&
			len(f.intervalLast) == 0 && !f.intervalControl && !f.pinRelinquished {
			initialized = inlineEntryConstantLocals(t.body, params, localTypes)
			if t.tupleLoop() {
				loopInitialized = inlineLoopEntryInitializedLocals(f.m, t.body, params, localTypes) &^ initialized
				initialized |= loopInitialized
			}
		}
		z := regNone
		for i := params; i < nLocals; i++ {
			local := base + i
			if i < 64 && initialized&(uint64(1)<<i) != 0 {
				f.realizeLocalRefs(local, nil)
				if _, floating, pinned := f.pinReg(local); pinned && !floating {
					// The first source write replaces this dead home before any get.
					// Do not rematerialize an older lazy zero over that new value.
					f.locals[local].state = lsReg
				} else {
					f.locals[local].state = lsMem
				}
				f.invalidateGCLoadFactsForLocal(local)
				f.invalidateGCLocalTypeFact(local)
				if loopInitialized&(uint64(1)<<i) != 0 {
					f.stats.peep("inline-loop-entry-init")
				} else {
					f.stats.peep("inline-entry-constant-init")
				}
				continue
			}
			if reg, floating, pinned := f.pinReg(local); pinned && !floating {
				f.realizeLocalRefs(local, nil)
				f.a.XorSelf32(reg)
				f.locals[local].state = lsReg
				f.invalidateGCLoadFactsForLocal(local)
				f.invalidateGCLocalTypeFact(local)
				continue
			}
			if z == regNone {
				z = f.allocReg(0)
				f.a.XorSelf32(z)
			}
			for s := 0; s < localTypes[i].stackSlots(); s++ {
				f.a.Store64(RSP, f.localAddr(local)+int32(8*s), z)
			}
			f.locals[local].state = lsMem
			f.invalidateGCLoadFactsForLocal(local)
			f.invalidateGCLocalTypeFact(local)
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
func (f *fn) inlineBodyCtrl(t *inlineTarget, constants *inlineTailConstants) error {
	previousCompare := f.inlineTailCompare
	f.inlineTailCompare = inlineTailCompare{active: t.tailLoop(), lastCompare: -1, reuseResume: -1}
	defer func() {
		f.inlineTailCompare = previousCompare
		f.inlineTailCompare.reuseResume = -1
	}()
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
	f.setFrameBaseTypePrefix(&fr, fr.height)
	f.captureGCFrameShape(&fr)
	if f.inlineTupleLoopFallthrough(t) {
		fr.set(ctrlRegMerge1, false)
		fr.set(ctrlInlineFallthrough, true)
	} else {
		f.flush()
	}
	f.pushCtrl(&fr)

	prevRet := f.inlineRetFrame
	f.inlineRetFrame = len(f.ctrl) - 1
	oldTail := f.inlineTailLoopFrame
	oldArgumentStart := f.inlineTailArgumentStart
	f.inlineTailArgumentStart = -1
	oldRoot, oldPartner, oldCopyBytes := f.inlineTailRoot, f.inlineTailPartner, f.inlineTailCopyBytes

	oldBytes, oldDepth, oldSource := f.inlineTailExpandBytes, f.inlineTailExpandDepth, f.inlineTailSourceFrame
	f.inlineTailExpandBytes, f.inlineTailExpandDepth, f.inlineTailSourceFrame = 0, 0, 0

	limit := minCtrl
	if t.tailLoop() {
		f.configureInlineTailCycle(t)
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
		// Only compiler-generated backedges enter this loop, and they carry no
		// results. Its sole exit can retain the enclosing boundary's result home.
		loop := &f.ctrl[len(f.ctrl)-1]
		loop.set(ctrlRegMerge1, f.ctrl[f.inlineRetFrame].has(ctrlRegMerge1))
		if loop.has(ctrlRegMerge1) {
			f.stats.peep("inline-tail-result-register")
		}
		f.inlineTailLoopFrame = len(f.ctrl)
		if constants != nil {
			loop.controlSite = -2
			constants.entry = &inlineTailPeelEntry{}
			f.inlineTailExpandBytes = inlineTailExpansionBytes
			if _, err := f.tryExpandInlineTail(t, constants); err != nil {
				return err
			}
			loop = &f.ctrl[f.inlineTailLoopFrame-1]
			f.setDepthTypesWithGCRoots(f.frameBaseTypes(loop), f.frameBaseGCRoots(loop))
			f.setLocalsState(f.frameBranchState(loop))
			f.unreachable = false
			if f.compactLoopAlign32 {
				f.a.AlignLoop64()
			} else {
				f.a.AlignLoop()
			}
			loop.controlSite = f.a.Len()
			for _, site := range constants.entry.sites {
				f.a.PatchRel32(site, loop.controlSite)
			}
			f.inlineTailExpandBytes = 0
			f.stats.peep("inline-tail-entry-peel")
		}
		limit++
		f.hasLoop = true
		if f.sc != nil {
			f.sc.directPreparedBounded = false
		}
	}
	err := f.bodyLoop(wasm.NewReader(t.body), limit)
	if err == nil && t.tailLoop() {
		err = f.opEnd()
	}
	f.inlineTailLoopFrame = oldTail
	f.inlineTailArgumentStart = oldArgumentStart
	f.inlineTailRoot, f.inlineTailPartner, f.inlineTailCopyBytes = oldRoot, oldPartner, oldCopyBytes

	f.inlineTailExpandBytes, f.inlineTailExpandDepth, f.inlineTailSourceFrame = oldBytes, oldDepth, oldSource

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
		if f.gcLocalTypeFactsEnabled() && (f.gcPendingReference.valid() || f.gcLocalTypeFacts.n != 0) {
			f.prepareGCLocalTypeFacts(op)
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
	if f.s.pendingEffects&pendingLocalRef == 0 {
		return
	}
	inRange := func(idx int) bool { return idx >= lo && idx < hi }
	for e := f.s.next(f.s.head); e != f.s.head; {
		next := f.s.next(e)
		switch {
		case e.isValue() && (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && inRange(e.st.index()):
			f.materializeByType(e)
		case e.isValue() && e.st.kind == stMemRef && inRange(e.st.memBorrow()):
			f.materializeByType(e)
		case e.isDeferred() && f.s.subtreeRefsLocalRange(e, lo, hi):
			f.condense(e, regNone)
		}
		e = next
	}
}

// subtreeRefsLocalRange reports whether the valent block rooted at e reads any
// local in [lo, hi).
func (s *stack) subtreeRefsLocalRange(e *elem, lo, hi int) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return (e.st.kind == stLocalRef || e.st.kind == stLocalReg) && e.st.index() >= lo && e.st.index() < hi
	}
	if e.isDeferred() {
		return s.subtreeRefsLocalRange(s.child0(e), lo, hi) || s.subtreeRefsLocalRange(s.child1(e), lo, hi)
	}
	return false
}
