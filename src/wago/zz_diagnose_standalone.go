// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_standalone

package wago

import (
	"fmt"
	"time"
)

const FailureCaseSchema = "wago.case/v1"

type CaseValue struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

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

type DiagnosisReport struct {
	ModuleName          string         `json:"module_name,omitempty"`
	Export              string         `json:"export"`
	Arch                string         `json:"arch"`
	ModuleBytes         int            `json:"module_bytes"`
	DivergenceFound     bool           `json:"divergence_found"`
	DivergenceKind      string         `json:"divergence_kind,omitempty"`
	Summary             string         `json:"summary"`
	ConservativeResults []CaseValue    `json:"conservative_results,omitempty"`
	ConservativeTrap    string         `json:"conservative_trap,omitempty"`
	OptimizedResults    []CaseValue    `json:"optimized_results,omitempty"`
	OptimizedTrap       string         `json:"optimized_trap,omitempty"`
	FirstMemoryDiff     *MemoryRunDiff `json:"first_memory_diff,omitempty"`
	StateDiffSummary    string         `json:"state_diff_summary,omitempty"`
	ResponsibleFunc     int            `json:"responsible_func"`
	ResponsibleFuncName string         `json:"responsible_func_name,omitempty"`
	ResponsiblePass     string         `json:"responsible_pass,omitempty"`
	BisectionSteps      int            `json:"bisection_steps"`
}

func RecordCase(moduleName string, wasmBytes []byte, export string, args []Value) (*FailureCase, error) {
	return nil, fmt.Errorf("wago: compiler diagnosis is unavailable in standalone builds")
}

func (fc *FailureCase) SaveCaseFile(path string) error {
	return fmt.Errorf("wago: compiler diagnosis is unavailable in standalone builds")
}

func LoadCaseFile(path string) (*FailureCase, error) {
	return nil, fmt.Errorf("wago: compiler diagnosis is unavailable in standalone builds")
}

func DiagnoseCase(fc *FailureCase) (*DiagnosisReport, error) {
	return nil, fmt.Errorf("wago: compiler diagnosis is unavailable in standalone builds")
}

func EmitRegressionTest(testName string, fc *FailureCase, report *DiagnosisReport) string {
	return ""
}
