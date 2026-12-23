// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"sync"
	"sync/atomic"

	"github.com/wago-org/wago/internal/buildfeatures"
)

// ValidationFeatures enables release-specific validation rules without making
// them part of the default product claim. A feature may validate here while the
// frontend/runtime still reject execution explicitly.
type ValidationFeatures struct {
	CompactImports       bool
	MultiMemory          bool
	ExtendedConstGlobals bool // prior immutable local global.get in constant expressions
	GCConstExpr          bool // internal staged admission for GC allocation/conversion constant expressions
	CustomPageSizes      bool // custom linear-memory page sizes (1 byte or 64 KiB)
	StackSwitching       bool // typed continuations (cont.new, cont.bind, suspend, resume, switch)
}

// ValidationLimits bounds implementation resources consumed by one module.
// MaxFunctionLocals counts function parameters and declared locals together.
// MaxMemoriesPerModule counts imported and local memories. A zero field selects
// its default value.
type ValidationLimits struct {
	MaxFunctionLocals    uint32
	MaxMemoriesPerModule uint32
}

// DefaultMaxFunctionLocals is the largest count represented by the current
// uint16-backed compiler metadata. Native frame safety is checked separately.
const DefaultMaxFunctionLocals uint32 = MaximumFunctionLocals

// DefaultMaxMemoriesPerModule is the ordinary validation ceiling. It matches
// the WebAssembly JavaScript API implementation limit. The configurable maximum
// cannot exceed the Linux process registry capacity.
const DefaultMaxMemoriesPerModule uint32 = 100

// MaximumFunctionLocals is the largest configurable validation ceiling.
const MaximumFunctionLocals uint32 = 1<<16 - 1

// MaximumMemoriesPerModule is the largest configurable validation ceiling.
const MaximumMemoriesPerModule uint32 = 4096

var defaultValidationLimits = ValidationLimits{
	MaxFunctionLocals:    DefaultMaxFunctionLocals,
	MaxMemoriesPerModule: DefaultMaxMemoriesPerModule,
}

// ValidateModule validates module-level indexes and typechecks function bodies.
// The default path consumes raw BodyBytes produced by DecodeModule instead of a
// structured function-body instruction tree. Programmatically constructed tests
// may still supply Func.Body instructions when BodyBytes is empty. The default
// preserves the WebAssembly 2.0 single-memory validation boundary.
func ValidateModule(m *Module) error {
	return validateModuleWithWorkersFeaturesAndLimits(m, nil, 1, ValidationFeatures{}, defaultValidationLimits)
}

// ValidateModuleWithWorkers is ValidateModule with bounded function-body
// parallelism. Module-level declarations, element initializer expressions, and
// other constant expressions are validated serially first. workers <= 1 retains
// the allocation-minimal serial path; larger values are capped by the local-
// function count. If multiple functions are invalid, the lowest function index
// wins regardless of completion order.
func ValidateModuleWithWorkers(m *Module, workers int) error {
	return validateModuleWithWorkersFeaturesAndLimits(m, nil, workers, ValidationFeatures{}, defaultValidationLimits)
}

// ValidateModuleWithFeatures validates a module under explicitly staged release
// features. Unsupported execution remains the frontend's responsibility.
func ValidateModuleWithFeatures(m *Module, features ValidationFeatures) error {
	return validateModuleWithWorkersFeaturesAndLimits(m, nil, 1, features, defaultValidationLimits)
}

// ValidateModuleWithFeaturesAndWorkers combines explicitly staged validation
// features with bounded function-body parallelism.
func ValidateModuleWithFeaturesAndWorkers(m *Module, features ValidationFeatures, workers int) error {
	return validateModuleWithWorkersFeaturesAndLimits(m, nil, workers, features, defaultValidationLimits)
}

// ValidateModuleWithConfig validates a module with explicit feature, worker,
// and resource-limit policy.
func ValidateModuleWithConfig(m *Module, features ValidationFeatures, workers int, limits ValidationLimits) error {
	return validateModuleWithWorkersFeaturesAndLimits(m, nil, workers, features, limits)
}

func validateModuleWithWorkersFeaturesAndLimits(m *Module, direct *directValidationEnv, workers int, features ValidationFeatures, limits ValidationLimits) error {
	return validateModuleWithWorkersFeaturesAndLimitsAnalysis(m, direct, workers, features, limits, nil)
}

const idleValidatorControlBytes = 64 << 10

// A single serial validation can borrow the idle control stack. Concurrent
// validations proceed with their own buffers. The idle frames hold no slices
// into a previous module.
var idleValidatorControl struct {
	claimed    atomic.Bool
	frames     []ctrlFrame
	fv         funcValidator
	scratch    scalarRunScratch
	fastTables fastValidateModuleTables
}

type validationSegmentCounts struct {
	elem uint32
	data uint32
}

// validateFunctionsParallel is split from the serial path so its goroutine
// closure and worker bookkeeping cannot escape into or allocate on serial
// validation. Each worker owns one funcValidator. The module/direct metadata and
// declared-function bits are immutable, the component-type cache is frozen, and
// the serial const-expression validator is no longer reachable from body checks.
func (v *moduleValidator) validateFunctionsParallel(workers int) error {
	importedFuncs := len(v.importsOfKind(ExternFunc))
	widths := moduleMemargWidths(v.m)
	type result struct {
		index          int
		err            error
		elemStateCount uint32
		dataStateCount uint32
	}
	results := make([]result, workers)
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := 0; worker < workers; worker++ {
		worker := worker
		go func() {
			defer wg.Done()
			fv := funcValidator{moduleValidator: v}
			var op directOp
			var summary validationSegmentCounts
			defer func() {
				results[worker].elemStateCount = summary.elem
				results[worker].dataStateCount = summary.data
			}()
			for {
				i := int(next.Add(1) - 1)
				if i >= len(v.m.Code) {
					return
				}
				counts, err := v.validateFunction(&fv, &op, i, importedFuncs, widths)
				if err != nil {
					results[worker] = result{index: i, err: err}
					return
				}
				summary.merge(counts)
			}
		}()
	}
	wg.Wait()
	lowest := len(v.m.Code)
	var first error
	for i := range results {
		if results[i].err != nil && results[i].index < lowest {
			lowest = results[i].index
			first = results[i].err
		}
	}
	if first == nil && v.analysis != nil {
		for i := range results {
			v.analysis.elemStateCount = max(v.analysis.elemStateCount, results[i].elemStateCount)
			v.analysis.dataStateCount = max(v.analysis.dataStateCount, results[i].dataStateCount)
		}
	}
	return first
}

// freezeCompCache resolves every valid flat type index before workers start.
// Function validation then performs concurrent read-only map lookups. Invalid
// body immediates may still miss the cache; resolvedCompType computes those
// without mutating the frozen map so malformed modules remain race-free.
func (v *moduleValidator) freezeCompCache() {
	v.ensureTypeIndex()
	if v.plainFunctionTypes {
		return
	}
	typeCount := len(v.flatSubTypes)
	for i := 0; i < typeCount; i++ {
		_, _ = v.resolvedCompType(TypeIdx{Index: uint32(i)})
	}
	v.compCacheFrozen = true
}

type moduleValidator struct {
	importIndexes    [5][]uint32
	importIndexReady bool
	m                *Module
	funcIndex        int
	direct           *directValidationEnv
	features         ValidationFeatures
	limits           ValidationLimits
	analysis         *ValidatedModuleAnalysis
	// analysisFuncBase converts the absolute funcIndex already carried by a
	// funcValidator into the caller-owned declared-function summary index.
	analysisFuncBase int

	// A validated table of singleton, primitive function types can be read
	// directly from the module. No indexes or resolved copies are needed.
	plainFunctionTypes bool
	hasDeclarationRefs bool

	// declaredFuncBits is the module validation context's declared function-
	// reference set. The inline word keeps the common <=64-function module from
	// allocating; larger modules use one bounded bitset allocation.
	declaredFuncBits []uint64
	declaredFuncBuf  [1]uint64

	// compCache memoizes resolveCompTypeRecIndexes keyed by flat type index. The
	// module's types are immutable during validation, so a given non-recursive
	// type index always resolves to the same CompType. funcTypeFromTypeIdx and
	// compTypeFromTypeIdx are called once per block/call/call_indirect, and
	// re-resolving allocated fresh Params/Results slices plus a CompType each
	// time; caching returns a shared read-only pointer instead.
	compCacheSmall  [16]compCacheEntry
	compCacheMask   uint16
	compCache       map[uint32]compCacheEntry
	compCacheFrozen bool

	// Type-section indexes are built once and reused by GC subtype validation.
	// Without them, every flat or recursive-group lookup rescans preceding groups.
	typeIndexReady bool
	flatSubTypes   []moduleSubTypeRef
	typeGroupBases []int
	// Built after subtype validation. Function workers only read these slices.
	superEnter []uint32
	superExit  []uint32

	// constFV is serial module-validation scratch for global/table/data offsets
	// and element initializer expressions. Function-body validation never reaches
	// it: table.init reads the element type metadata validated in this phase.
	constFV       *funcValidator
	constDirectOp *directOp // allocated lazily and reused across byte-backed initializers
}

type compCacheEntry struct {
	ct *CompType
	ok bool
}

const (
	maxTable32Limit  = uint64(1<<32 - 1)
	maxMemory32Pages = uint64(1 << 16)
	maxMemory64Pages = uint64(1 << 48)
)

func (v *moduleValidator) err(c ValidationErrorCode, d string) error {
	return &ValidationError{Code: c, Func: v.funcIndex, Detail: d}
}

func (v *moduleValidator) isDeclaredFunc(idx uint32) bool {
	word := idx / 64
	return uint(word) < uint(len(v.declaredFuncBits)) && v.declaredFuncBits[word]&(uint64(1)<<(idx%64)) != 0
}

func (v *moduleValidator) validateExternType(et ExternType) error {
	switch et.Kind {
	case ExternFunc:
		if v.funcTypeFromTypeIdx(et.FuncType()) == nil {
			return v.err(ErrUnknownType, "import func")
		}
	case ExternTable:
		return v.validateTableType(et.TableType())
	case ExternMem:
		return v.validateMemType(et.MemType())
	case ExternGlobal:
		return v.validateValType(et.value)
	case ExternTag:
		if buildfeatures.ExceptionHandling == 0 {
			return v.err(ErrUnsupportedFeature, "exception-handling is disabled in this build")
		}
		return v.validateTagType(et.TagType(), "import tag")
	}
	return nil
}

func (v *moduleValidator) validateTagType(tag TagType, detail string) error {
	ft := v.funcTypeFromTypeIdx(tag.Type)
	if ft == nil {
		return v.err(ErrUnknownType, detail)
	}
	if len(ft.Results) != 0 && (buildfeatures.StackSwitching == 0 || !v.features.StackSwitching) {
		return v.err(ErrTypeMismatch, "non-empty tag result type")
	}
	return nil
}

func (v *moduleValidator) validateFieldTypeInRecGroup(ft FieldType, recGroup int) error {
	return v.validateStorageTypeInRecGroup(ft.Storage(), recGroup)
}

func (v *moduleValidator) validateStorageTypeInRecGroup(st StorageType, recGroup int) error {
	if st.Packed() {
		switch st.Pack() {
		case PackI8, PackI16:
			return nil
		default:
			return v.err(ErrUnknownType, "packed storage")
		}
	}
	return v.validateValTypeInRecGroup(st.Val(), recGroup)
}

func (v *moduleValidator) validateHeapType(ht HeapType) error {
	return v.validateHeapTypeInRecGroup(ht, -1)
}

// globalType returns the resolved global type by value. Imported types are
// packed, so returning a pointer would force their reconstructed value to
// escape on every global.get/global.set validation.
func (v *moduleValidator) globalType(idx uint32) (GlobalType, bool) {
	indexes := v.importsOfKind(ExternGlobal)
	n := uint32(len(indexes))
	if idx < n {
		im := &v.m.Imports[indexes[idx]]
		return im.Type.GlobalType(), true
	}
	local := int(idx - n)
	if local < 0 || local >= len(v.m.Globals) {
		return GlobalType{}, false
	}
	return v.m.Globals[local].Type, true
}

// memoryType returns the resolved memory type by value. Imported types are
// packed, so returning a pointer would make reconstruction escape on every
// load/store validated by checkMemArg.
func (v *moduleValidator) memoryType(idx uint32) (MemType, bool) {
	indexes := v.importsOfKind(ExternMem)
	n := uint32(len(indexes))
	if idx < n {
		im := &v.m.Imports[indexes[idx]]
		return im.Type.MemType(), true
	}
	local := int(idx - n)
	if local < 0 || local >= len(v.m.Memories) {
		return MemType{}, false
	}
	return v.m.Memories[local], true
}

// elemRefType returns previously validated element metadata for table.init.
// It deliberately does not revisit initializer expressions: those are checked
// serially by validateElem before any function worker can start.
func (v *funcValidator) elemRefType(index uint32) (RefType, error) {
	if v.direct != nil {
		return v.directElemRefType(index)
	}
	if uint64(index) >= uint64(len(v.m.Elements)) {
		return RefType{}, v.verr(ErrUnknownTable, "table.init elem")
	}
	e := &v.m.Elements[index]
	switch e.Kind.Kind {
	case ElemFuncs:
		return Ref(false, AbsHeap(HeapFunc), false), nil
	case ElemFuncExprs:
		return FuncRef.Ref(), nil
	case ElemTypedExprs:
		return e.Kind.Ref, nil
	default:
		return RefType{}, v.verr(ErrTypeMismatch, "unknown element kind")
	}
}

type val struct {
	t ValType
}

// Canonical value types use lo bits only through bit49. Keep the validator's
// polymorphic-stack marker in an otherwise unused bit, preserving all64 bits
// of hi for exact resolved type coordinates. Bot and reference bottom remain
// ordinary known types; this marker never enters a module declaration.
const unknownValidationBit = uint64(1) << 63

func nonNullValidationType(x val) ValType {
	if x.unknown() {
		// A reference instruction constrains value bottom to reference bottom.
		return RefVal(Ref(false, HeapType{lo: uint64(heapBottom)}, false))
	}
	return RefVal(x.t.Ref().WithNullable(false))
}

type ctrlKind uint8

const (
	ctrlFunc ctrlKind = iota
	ctrlBlock
	ctrlLoop
	ctrlIf
	ctrlTry
)

type ctrlFrame struct {
	in, out []ValType
	height  int
	// initHeight is the local-initialization log watermark at control entry.
	// Initializations performed inside a block do not escape that block; an
	// else arm likewise restarts from the if entry state.
	initHeight int

	// Byte-backed binary validation does not build nested If instruction bodies,
	// so it tracks then/else arms while streaming opcodes. ifThenHeight records
	// the operand-stack height at the end of the then-arm (after its results were
	// re-pushed) so the else-arm end can confirm both arms leave the same shape.
	ifThenHeight int
	// branchTableEpoch marks whether this exact label frame has already been
	// checked by the current br_table.
	branchTableEpoch uint32
	kind             ctrlKind
	unreachable      bool
	ifSeenElse       bool
}

type funcValidator struct {
	*moduleValidator
	funcIndex int
	vals      []val
	ctrls     []ctrlFrame
	// Small inline backing stores cover the common straight-line function and
	// const-expression cases without heap-allocating separate stack slices. Larger
	// or deeply nested functions still grow normally and reuse that capacity.
	valBuf          [2]val
	ctrlBuf         [1]ctrlFrame
	constResult     [1]ValType
	localParams     []ValType
	localRuns       []LocalRun
	localRunEnds    []uint64
	localLookupWork uint64
	localCount      uint64
	// Non-nullable reference locals have no default value. Track successful
	// local.set/local.tee operations sparsely and roll them back at structured
	// control boundaries. The map grows only with locals actually initialized by
	// the function body, not with an attacker-controlled declared local count.
	initializedLocals map[uint32]struct{}
	localInitLog      []uint32
	constGlobalLimit  int // globals below this absolute index are visible to a const expression
	// branchTableEpoch is packed before constOnly. Each
	// funcValidator owns its control frames, including under parallel validation.
	branchTableEpoch  uint32
	constOnly         bool
	branchTableLabels []uint32 // transient labels for one streamed instruction
	// rd is reused across bodies validated by this funcValidator so the byte
	// cursor is not heap-allocated per function/const-expression.
	rd reader
	// opExt is a scratch instruction-immediate payload reused across the streamed
	// opcodes of one body. decodeDirectOp fills it and stepDirectOp consumes it
	// immediately without retaining the pointer, so a single buffer avoids a heap
	// instrExt per memory/br_table/select/ref.null or payload-bearing GC/SIMD
	// instruction.
	opExt instrExt
}

func (v *funcValidator) verr(c ValidationErrorCode, d string) error {
	return &ValidationError{Code: c, Func: v.funcIndex, Detail: d}
}

func (v *funcValidator) validateFunc(fn Func, ft *CompType) error {
	v.localParams = ft.Params
	v.localRuns = fn.Locals.Runs
	var overflow bool
	v.localCount, overflow = LocalCount(ft.Params, fn.Locals.Runs)
	if overflow {
		return v.verr(ErrInvalidLimitRange, "local count overflow")
	}
	if v.localCount > uint64(v.limits.MaxFunctionLocals) {
		return v.verr(ErrInvalidLimitRange, "parameter and local count exceeds configured limit")
	}
	v.prepareLocalLookup()
	for _, run := range fn.Locals.Runs {
		if err := v.validateValType(run.Type); err != nil {
			return err
		}
	}
	v.resetLocalInitialization()
	v.pushCtrl(ctrlFunc, nil, ft.Results)
	for _, in := range fn.Body.Instrs {
		if err := v.step(&in); err != nil {
			return err
		}
	}
	_, err := v.popCtrl()
	return err
}

// Reuse small indexes freely, but discard a large high-water mark when moving
// to substantially smaller functions. Similarly sized functions still reuse it.
const smallLocalRunIndexCapacity = 1024

func (v *funcValidator) indexLocalRuns() {
	v.localRunEnds = v.localRunEnds[:0]
	if len(v.localRuns) <= 2 {
		return
	}
	if cap(v.localRunEnds) < len(v.localRuns) {
		v.localRunEnds = make([]uint64, len(v.localRuns))
	} else {
		v.localRunEnds = v.localRunEnds[:len(v.localRuns)]
	}
	end := uint64(len(v.localParams))
	for i, run := range v.localRuns {
		end += uint64(run.Count)
		v.localRunEnds[i] = end
	}
}

func (v *funcValidator) initializeLocal(idx uint32, t ValType) {
	if uint64(idx) < uint64(len(v.localParams)) || t.Kind() != ValRef || t.Ref().Nullable() {
		return
	}
	if _, ok := v.initializedLocals[idx]; ok {
		return
	}
	if v.initializedLocals == nil {
		v.initializedLocals = make(map[uint32]struct{})
	}
	v.initializedLocals[idx] = struct{}{}
	v.localInitLog = append(v.localInitLog, idx)
}

func absHeapSubtype(a, b AbsHeapType) bool {
	if a == b {
		return true
	}
	switch a {
	case HeapNoFunc:
		return b == HeapFunc
	case HeapNoExtern:
		return b == HeapExtern
	case HeapNoExn:
		return b == HeapExn
	case HeapNoCont:
		return b == HeapCont
	case HeapNone:
		return b == HeapAny || b == HeapEq || b == HeapStruct || b == HeapArray || b == HeapI31
	case HeapI31, HeapStruct, HeapArray:
		return b == HeapEq || b == HeapAny
	case HeapEq:
		return b == HeapAny
	}
	return false
}

// Single-value block results are by far the most common non-void block
// signature. Returning a shared read-only slice avoids allocating a one-element
// []ValType for every such block/loop/if. blockSig results are only ever read
// (stored in ctrlFrame.in/out, iterated by popAll/pushAll, returned by label).
var (
	blockOutI32  = []ValType{I32}
	blockOutI64  = []ValType{I64}
	blockOutF32  = []ValType{F32}
	blockOutF64  = []ValType{F64}
	blockOutV128 = []ValType{V128}
)
