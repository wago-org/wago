// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecordDiagnoseAndEmitRegressionTest(t *testing.T) {
	wasmBytes := buildSnapshotStateModule(1)

	// Record a .wcase bundle for write_u32(0x100, 0x12345678).
	fc, err := RecordCase("snapshot_state", wasmBytes, "write_u32", []Value{ValueI32(0x100), ValueI32(0x12345678)})
	if err != nil {
		t.Fatalf("RecordCase: %v", err)
	}
	if fc.Schema != FailureCaseSchema {
		t.Fatalf("Schema = %q, want %q", fc.Schema, FailureCaseSchema)
	}
	if fc.Export != "write_u32" || len(fc.Args) != 2 {
		t.Fatalf("unexpected FailureCase metadata: export=%q args=%d", fc.Export, len(fc.Args))
	}

	// Save and reload .wcase round-trip.
	casePath := filepath.Join(t.TempDir(), "repro.wcase")
	if err := fc.SaveCaseFile(casePath); err != nil {
		t.Fatalf("SaveCaseFile: %v", err)
	}
	loaded, err := LoadCaseFile(casePath)
	if err != nil {
		t.Fatalf("LoadCaseFile: %v", err)
	}
	if loaded.Export != fc.Export || len(loaded.WasmBytes) != len(fc.WasmBytes) {
		t.Fatalf("loaded case mismatch: export=%q len=%d", loaded.Export, len(loaded.WasmBytes))
	}

	// Differential diagnosis on a sound module should report no divergence.
	report, err := DiagnoseCase(loaded)
	if err != nil {
		t.Fatalf("DiagnoseCase: %v", err)
	}
	if report.DivergenceFound {
		t.Fatalf("unexpected divergence on sound module: %+v", report)
	}
	if report.ResponsibleFunc != -1 {
		t.Fatalf("ResponsibleFunc = %d, want -1", report.ResponsibleFunc)
	}

	// Emitted Go regression test must be valid Go syntax.
	src := EmitRegressionTest("TestRegressionSnapshotWrite", loaded, report)
	if !strings.Contains(src, "func TestRegressionSnapshotWrite(t *testing.T)") {
		t.Fatalf("emitted test missing expected function name:\n%s", src)
	}
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, "repro_test.go", src, parser.AllErrors); err != nil {
		t.Fatalf("emitted Go test failed to parse: %v\n%s", err, src)
	}
}
