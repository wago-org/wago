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
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// FailureCaseSchema identifies the portable .wcase bundle schema version.
const FailureCaseSchema = "wago.case/v1"

// CaseValue encodes a typed scalar Wasm argument or result in a .wcase file.
type CaseValue struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// FailureCase is a portable, self-contained reproducer bundle (.wcase) for
// differential compiler debugging (`wago record` / `wago diagnose`).
type FailureCase struct {
	Schema          string      `json:"schema"`
	ModuleName      string      `json:"module_name,omitempty"`
	WasmBytes       []byte      `json:"wasm_bytes"`
	Export          string      `json:"export"`
	Args            []CaseValue `json:"args,omitempty"`
	ExpectedResults []CaseValue `json:"expected_results,omitempty"`
	ExpectedTrap    string      `json:"expected_trap,omitempty"`
	Arch            string      `json:"arch"`
	RecordedAt      time.Time   `json:"recorded_at"`
}

// DiagnosisReport describes the outcome of running differential execution and
// automated function/pass bisection on a FailureCase.
type DiagnosisReport struct {
	ModuleName          string         `json:"module_name,omitempty"`
	Export              string         `json:"export"`
	Arch                string         `json:"arch"`
	ModuleBytes         int            `json:"module_bytes"`
	DivergenceFound     bool           `json:"divergence_found"`
	DivergenceKind      string         `json:"divergence_kind,omitempty"` // "return", "trap", "state", "expected_mismatch"
	Summary             string         `json:"summary"`
	ConservativeResults []CaseValue    `json:"conservative_results,omitempty"`
	ConservativeTrap    string         `json:"conservative_trap,omitempty"`
	OptimizedResults    []CaseValue    `json:"optimized_results,omitempty"`
	OptimizedTrap       string         `json:"optimized_trap,omitempty"`
	FirstMemoryDiff     *MemoryRunDiff `json:"first_memory_diff,omitempty"`
	StateDiffSummary    string         `json:"state_diff_summary,omitempty"`
	ResponsibleFunc     int            `json:"responsible_func"` // -1 if none/not isolated
	ResponsibleFuncName string         `json:"responsible_func_name,omitempty"`
	ResponsiblePass     string         `json:"responsible_pass,omitempty"`
	BisectionSteps      int            `json:"bisection_steps"`
}

// RecordCase executes export(args...) under conservative T1 compilation to
// establish an oracle result and returns a portable FailureCase bundle.
func RecordCase(moduleName string, wasmBytes []byte, export string, args []Value) (*FailureCase, error) {
	if len(wasmBytes) < 8 {
		return nil, fmt.Errorf("wago: record case: wasm bytes too short")
	}
	if export == "" {
		return nil, fmt.Errorf("wago: record case: export name required")
	}
	fc := &FailureCase{
		Schema:     FailureCaseSchema,
		ModuleName: moduleName,
		WasmBytes:  append([]byte(nil), wasmBytes...),
		Export:     export,
		Args:       encodeCaseValues(args),
		Arch:       goruntime.GOARCH,
		RecordedAt: time.Now().UTC(),
	}
	// Capture conservative T1 oracle outcome.
	out, err := executeCaseRun(wasmBytes, export, args, true, nil, 0)
	if out.snap != nil {
		_ = out.snap.Close()
	}
	if err != nil {
		fc.ExpectedTrap = err.Error()
	} else {
		fc.ExpectedResults = encodeCaseValues(out.results)
	}
	return fc, nil
}

// SaveCaseFile writes fc to path as formatted JSON (.wcase).
func (fc *FailureCase) SaveCaseFile(path string) error {
	if fc == nil {
		return fmt.Errorf("wago: save nil failure case")
	}
	raw, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		return fmt.Errorf("wago: marshal failure case: %w", err)
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, raw, 0o600)
}

// LoadCaseFile reads a .wcase file from disk.
func LoadCaseFile(path string) (*FailureCase, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("wago: read case %s: %w", path, err)
	}
	var fc FailureCase
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, fmt.Errorf("wago: parse case %s: %w", path, err)
	}
	if fc.Schema != FailureCaseSchema {
		return nil, fmt.Errorf("wago: unsupported case schema %q", fc.Schema)
	}
	if len(fc.WasmBytes) < 8 || fc.Export == "" {
		return nil, fmt.Errorf("wago: invalid failure case (missing wasm_bytes or export)")
	}
	return &fc, nil
}

type caseRunResult struct {
	results []Value
	trapErr error
	snap    *InstanceSnapshot
}

func executeCaseRun(wasmBytes []byte, export string, args []Value, forceAllT1 bool, overrides []t2.Tier, disableMask t2.PassDisableMask) (caseRunResult, error) {
	var res caseRunResult
	var compileErr error
	rt := NewRuntime()
	defer rt.Close()

	var mod *Module
	t2.WithDiagnoseOverrides(forceAllT1, overrides, disableMask, func() {
		mod, compileErr = rt.Compile(wasmBytes)
	})
	if compileErr != nil {
		return res, fmt.Errorf("compile: %w", compileErr)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		res.trapErr = err
		return res, err
	}
	defer inst.Close()

	vals, err := inst.InvokeValues(context.Background(), export, args...)
	if err != nil {
		res.trapErr = err
		if snap, serr := inst.Snapshot(); serr == nil {
			res.snap = snap
		}
		return res, err
	}
	res.results = vals
	if snap, serr := inst.Snapshot(); serr == nil {
		res.snap = snap
	}
	return res, nil
}

func outcomesDiverge(base, opt caseRunResult) (kind string, summary string, firstMem *MemoryRunDiff, stateSummary string) {
	if (base.trapErr != nil) != (opt.trapErr != nil) {
		return "trap", fmt.Sprintf("trap mismatch: conservative=%v, optimized=%v", base.trapErr, opt.trapErr), nil, ""
	}
	if base.trapErr != nil && opt.trapErr != nil {
		if base.trapErr.Error() != opt.trapErr.Error() {
			return "trap", fmt.Sprintf("trap message mismatch: conservative=%q, optimized=%q", base.trapErr.Error(), opt.trapErr.Error()), nil, ""
		}
		return "", "", nil, ""
	}
	bVals := encodeCaseValues(base.results)
	oVals := encodeCaseValues(opt.results)
	if len(bVals) != len(oVals) {
		return "return", fmt.Sprintf("result count mismatch: conservative=%d, optimized=%d", len(bVals), len(oVals)), nil, ""
	}
	for i := range bVals {
		if bVals[i] != oVals[i] {
			return "return", fmt.Sprintf("result[%d] mismatch: conservative=%s(%s), optimized=%s(%s)",
				i, bVals[i].Type, bVals[i].Value, oVals[i].Type, oVals[i].Value), nil, ""
		}
	}
	if base.snap != nil && opt.snap != nil {
		if sd, err := Compare(base.snap, opt.snap); err == nil && !sd.Equal() {
			var fm *MemoryRunDiff
			if r, ok := sd.FirstMemoryDiff(); ok {
				cp := r
				fm = &cp
			}
			return "state", fmt.Sprintf("post-execution state diverged (%d changed memory bytes, %d globals, %d tables)",
				sd.TotalChangedBytes(), len(sd.Globals), len(sd.Tables)), fm, sd.String()
		}
	}
	return "", "", nil, ""
}

// DiagnoseCase runs differential execution (conservative T1 vs optimized T2/T3)
// on fc. When a divergence is detected, it binary-searches the local function
// set via per-function tier overrides to isolate the responsible function and
// then bisects Railshot optimization pass groups.
func DiagnoseCase(fc *FailureCase) (*DiagnosisReport, error) {
	if fc == nil {
		return nil, fmt.Errorf("wago: diagnose nil case")
	}
	args, err := decodeCaseValues(fc.Args)
	if err != nil {
		return nil, fmt.Errorf("wago: decode case args: %w", err)
	}
	decoded, err := wasm.DecodeModule(fc.WasmBytes)
	if err != nil {
		return nil, fmt.Errorf("wago: decode case wasm: %w", err)
	}

	report := &DiagnosisReport{
		ModuleName:      fc.ModuleName,
		Export:          fc.Export,
		Arch:            goruntime.GOARCH,
		ModuleBytes:     len(fc.WasmBytes),
		ResponsibleFunc: -1,
	}

	baseRun, _ := executeCaseRun(fc.WasmBytes, fc.Export, args, true, nil, 0)
	if baseRun.snap != nil {
		defer baseRun.snap.Close()
	}
	optRun, _ := executeCaseRun(fc.WasmBytes, fc.Export, args, false, nil, 0)
	if optRun.snap != nil {
		defer optRun.snap.Close()
	}

	report.ConservativeResults = encodeCaseValues(baseRun.results)
	if baseRun.trapErr != nil {
		report.ConservativeTrap = baseRun.trapErr.Error()
	}
	report.OptimizedResults = encodeCaseValues(optRun.results)
	if optRun.trapErr != nil {
		report.OptimizedTrap = optRun.trapErr.Error()
	}

	kind, summary, firstMem, stateSummary := outcomesDiverge(baseRun, optRun)
	if kind == "" {
		report.DivergenceFound = false
		report.Summary = "no divergence between conservative (T1) and optimized (T2/T3) execution"
		return report, nil
	}

	report.DivergenceFound = true
	report.DivergenceKind = kind
	report.Summary = summary
	report.FirstMemoryDiff = firstMem
	report.StateDiffSummary = stateSummary

	// Binary-search over local functions [0..nFuncs) to isolate the single
	// function whose T2/T3 promotion triggers the divergence.
	nFuncs := len(decoded.Code)
	if nFuncs > 0 {
		lo, hi := 0, nFuncs-1
		for lo < hi {
			mid := lo + (hi-lo)/2
			ov := make([]t2.Tier, nFuncs)
			for i := 0; i < nFuncs; i++ {
				if i <= mid {
					ov[i] = t2.TierT3
				} else {
					ov[i] = t2.TierT1
				}
			}
			report.BisectionSteps++
			probe, _ := executeCaseRun(fc.WasmBytes, fc.Export, args, false, ov, 0)
			divKind, _, _, _ := outcomesDiverge(baseRun, probe)
			if probe.snap != nil {
				_ = probe.snap.Close()
			}
			if divKind != "" {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		report.ResponsibleFunc = lo + decoded.ImportedFuncCount()
		for _, exp := range decoded.Exports {
			if exp.Index.Kind == wasm.ExternFunc && int(exp.Index.Index) == report.ResponsibleFunc {
				report.ResponsibleFuncName = exp.Name
				break
			}
		}
		if report.ResponsibleFuncName == "" && decoded.NameSec != nil {
			for _, assoc := range decoded.NameSec.FunctionNames {
				if int(assoc.Index) == report.ResponsibleFunc {
					report.ResponsibleFuncName = assoc.Name
					break
				}
			}
		}

		// Bisect optimization pass groups on the isolated function.
		ov := make([]t2.Tier, nFuncs)
		for i := range ov {
			ov[i] = t2.TierT1
		}
		ov[lo] = t2.TierT3
		for _, pg := range t2.DiagnosePassGroups {
			report.BisectionSteps++
			probe, _ := executeCaseRun(fc.WasmBytes, fc.Export, args, false, ov, pg.Mask)
			divKind, _, _, _ := outcomesDiverge(baseRun, probe)
			if probe.snap != nil {
				_ = probe.snap.Close()
			}
			if divKind == "" {
				report.ResponsiblePass = pg.Name
				break
			}
		}
	}

	return report, nil
}

// EmitRegressionTest renders a self-contained Go unit test reproducing fc and
// asserting conservative T1 vs optimized T2/T3 equivalence.
func EmitRegressionTest(testName string, fc *FailureCase, report *DiagnosisReport) string {
	if testName == "" {
		testName = "TestDiagnoseRegression"
	}
	var b strings.Builder
	b.WriteString("package wago_test\n\n")
	b.WriteString("import (\n\t\"context\"\n\t\"testing\"\n\n\t\"github.com/wago-org/wago\"\n)\n\n")
	if report != nil && report.DivergenceFound {
		fmt.Fprintf(&b, "// Auto-generated by wago diagnose (%s): %s\n", report.Arch, report.Summary)
		if report.ResponsibleFunc >= 0 {
			fmt.Fprintf(&b, "// Isolated function: %d (%s), pass: %s\n", report.ResponsibleFunc, report.ResponsibleFuncName, report.ResponsiblePass)
		}
	}
	fmt.Fprintf(&b, "func %s(t *testing.T) {\n", testName)
	b.WriteString("\twasmBytes := []byte{")
	for i, by := range fc.WasmBytes {
		if i%16 == 0 {
			b.WriteString("\n\t\t")
		}
		fmt.Fprintf(&b, "0x%02x, ", by)
	}
	b.WriteString("\n\t}\n")
	b.WriteString("\trt := wago.NewRuntime()\n\tdefer rt.Close()\n")
	b.WriteString("\tmod, err := rt.Compile(wasmBytes)\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tdefer mod.Close()\n")
	b.WriteString("\tinst, err := rt.Instantiate(context.Background(), mod)\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tdefer inst.Close()\n")
	var argExprs []string
	for _, a := range fc.Args {
		switch a.Type {
		case "i64":
			argExprs = append(argExprs, fmt.Sprintf("wago.ValueI64(%s)", a.Value))
		case "f32":
			argExprs = append(argExprs, fmt.Sprintf("wago.ValueF32(%s)", a.Value))
		case "f64":
			argExprs = append(argExprs, fmt.Sprintf("wago.ValueF64(%s)", a.Value))
		default:
			argExprs = append(argExprs, fmt.Sprintf("wago.ValueI32(%s)", a.Value))
		}
	}
	if len(argExprs) > 0 {
		fmt.Fprintf(&b, "\tres, err := inst.InvokeValues(context.Background(), %q, %s)\n", fc.Export, strings.Join(argExprs, ", "))
	} else {
		fmt.Fprintf(&b, "\tres, err := inst.InvokeValues(context.Background(), %q)\n", fc.Export)
	}
	if fc.ExpectedTrap != "" {
		b.WriteString("\tif err == nil {\n\t\tt.Fatalf(\"expected trap, got results %v\", res)\n\t}\n")
	} else {
		b.WriteString("\tif err != nil {\n\t\tt.Fatalf(\"unexpected error: %v\", err)\n\t}\n")
		if len(fc.ExpectedResults) > 0 {
			fmt.Fprintf(&b, "\tif len(res) != %d {\n\t\tt.Fatalf(\"got %%d results, want %d\", len(res))\n\t}\n",
				len(fc.ExpectedResults), len(fc.ExpectedResults))
		}
	}
	b.WriteString("}\n")
	return b.String()
}

func encodeCaseValues(vals []Value) []CaseValue {
	if len(vals) == 0 {
		return nil
	}
	out := make([]CaseValue, len(vals))
	for i, v := range vals {
		switch v.Type() {
		case ValI64:
			out[i] = CaseValue{Type: "i64", Value: strconv.FormatInt(v.I64(), 10)}
		case ValF32:
			out[i] = CaseValue{Type: "f32", Value: strconv.FormatFloat(float64(v.F32()), 'g', -1, 32)}
		case ValF64:
			out[i] = CaseValue{Type: "f64", Value: strconv.FormatFloat(v.F64(), 'g', -1, 64)}
		default:
			out[i] = CaseValue{Type: "i32", Value: strconv.FormatInt(int64(v.I32()), 10)}
		}
	}
	return out
}

func decodeCaseValues(vals []CaseValue) ([]Value, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	out := make([]Value, len(vals))
	for i, cv := range vals {
		switch cv.Type {
		case "i64":
			v, err := strconv.ParseInt(cv.Value, 0, 64)
			if err != nil {
				return nil, err
			}
			out[i] = ValueI64(v)
		case "f32":
			v, err := strconv.ParseFloat(cv.Value, 32)
			if err != nil {
				return nil, err
			}
			out[i] = ValueF32(float32(v))
		case "f64":
			v, err := strconv.ParseFloat(cv.Value, 64)
			if err != nil {
				return nil, err
			}
			out[i] = ValueF64(v)
		default:
			v, err := strconv.ParseInt(cv.Value, 0, 32)
			if err != nil || v < math.MinInt32 || v > math.MaxInt32 {
				return nil, fmt.Errorf("invalid i32 %q: %v", cv.Value, err)
			}
			out[i] = ValueI32(int32(v))
		}
	}
	return out, nil
}
