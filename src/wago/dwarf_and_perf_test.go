// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wago-org/wago/tests/support/wasmtest"
)

// buildMinimalDWARFSections constructs a valid DWARF v4 .debug_abbrev,
// .debug_info, and .debug_line mapping code-section addresses [0..32) to
// file "src/app.rs" line 42.
func buildMinimalDWARFSections(file string, line int) (abbrev, info, lineSec []byte) {
	// .debug_abbrev: code 1 = DW_TAG_compile_unit (0x11), no children (0x00),
	// DW_AT_stmt_list (0x10) DW_FORM_sec_offset (0x17), terminator (0,0), table end (0).
	abbrev = []byte{
		0x01,       // abbrev code 1
		0x11,       // DW_TAG_compile_unit
		0x00,       // DW_CHILDREN_no
		0x10, 0x17, // DW_AT_stmt_list, DW_FORM_sec_offset
		0x00, 0x00, // end attributes
		0x00, // end abbrev table
	}

	// .debug_info: DWARF v4 compilation unit header (4-byte addr size) + abbrev 1 + stmt_list=0.
	var ib bytes.Buffer
	cuBody := []byte{
		0x04, 0x00, // version = 4
		0x00, 0x00, 0x00, 0x00, // debug_abbrev_offset = 0
		0x04,                   // address_size = 4
		0x01,                   // abbrev code 1
		0x00, 0x00, 0x00, 0x00, // DW_AT_stmt_list = 0
	}
	_ = binary.Write(&ib, binary.LittleEndian, uint32(len(cuBody)))
	ib.Write(cuBody)
	info = ib.Bytes()

	// .debug_line: DWARF v4 line program setting address=0, line=42, emit row,
	// advance pc+64, end_sequence.
	var hdr bytes.Buffer
	hdr.WriteByte(1)                                      // minimum_instruction_length
	hdr.WriteByte(1)                                      // maximum_operations_per_instruction (v4)
	hdr.WriteByte(1)                                      // default_is_stmt
	hdr.WriteByte(byte(0xfb))                             // line_base = -5
	hdr.WriteByte(14)                                     // line_range = 14
	hdr.WriteByte(13)                                     // opcode_base = 13
	hdr.Write([]byte{0, 1, 1, 1, 1, 0, 0, 0, 1, 0, 0, 1}) // standard_opcode_lengths[1..12]
	hdr.WriteByte(0)                                      // include_directories empty terminator
	// file_names: name\0, dir_idx=0, mtime=0, size=0
	hdr.WriteString(file)
	hdr.Write([]byte{0, 0, 0, 0})
	hdr.WriteByte(0) // end file_names

	var prog bytes.Buffer
	// DW_LNE_set_address (extended opcode 2, 4-byte address = 0)
	prog.Write([]byte{0x00, 0x05, 0x02, 0x00, 0x00, 0x00, 0x00})
	// DW_LNS_advance_line (opcode 3) by (line - 1) since initial line = 1
	prog.WriteByte(0x03)
	delta := line - 1
	for {
		b := byte(delta & 0x7f)
		delta >>= 7
		if (delta == 0 && b&0x40 == 0) || (delta == -1 && b&0x40 != 0) {
			prog.WriteByte(b)
			break
		}
		prog.WriteByte(b | 0x80)
	}
	// DW_LNS_copy (opcode 1) -> emit row at pc=0, line=42
	prog.WriteByte(0x01)
	// DW_LNS_advance_pc (opcode 2) by 64
	prog.Write([]byte{0x02, 0x40})
	// DW_LNE_end_sequence (extended opcode 1)
	prog.Write([]byte{0x00, 0x01, 0x01})

	var lb bytes.Buffer
	// unit_length = 2 (version) + 4 (header_length) + len(hdr) + len(prog)
	unitLen := uint32(2 + 4 + hdr.Len() + prog.Len())
	_ = binary.Write(&lb, binary.LittleEndian, unitLen)
	_ = binary.Write(&lb, binary.LittleEndian, uint16(4)) // version 4
	_ = binary.Write(&lb, binary.LittleEndian, uint32(hdr.Len()))
	lb.Write(hdr.Bytes())
	lb.Write(prog.Bytes())
	lineSec = lb.Bytes()
	return abbrev, info, lineSec
}

func customSection(name string, body []byte) []byte {
	payload := append(wasmtest.Name(name), body...)
	return wasmtest.Section(0, payload)
}

func buildDWARFTrappingModule(file string, line int) []byte {
	typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
	exportSec := wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("boom", 0, 0)))
	body := []byte{0x00, 0x00, 0x0b} // 0 locals, unreachable, end
	codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
	abbrev, info, lineSec := buildMinimalDWARFSections(file, line)
	return wasmtest.Module(
		typeSec, funcSec, exportSec, codeSec,
		customSection(".debug_abbrev", abbrev),
		customSection(".debug_info", info),
		customSection(".debug_line", lineSec),
	)
}

func TestDWARFTrapSymbolization(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildDWARFTrappingModule("src/app.rs", 42))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer mod.Close()

	// Direct LookupSourceLocation check.
	file, line, _, ok := mod.Compiled().LookupSourceLocation(0)
	if !ok || file != "src/app.rs" || line != 42 {
		t.Fatalf("LookupSourceLocation(0) = (%q, %d, %v), want (src/app.rs, 42, true)", file, line, ok)
	}

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	_, err = inst.Invoke("boom")
	var trapErr *TrapError
	if !errors.As(err, &trapErr) {
		t.Fatalf("expected *TrapError, got %v", err)
	}
	if len(trapErr.Frames) == 0 {
		t.Fatalf("expected trap frames, got none: %v", trapErr)
	}
	if trapErr.Frames[0].File != "src/app.rs" || trapErr.Frames[0].Line != 42 {
		t.Fatalf("frame[0] = %+v, want File=src/app.rs Line=42", trapErr.Frames[0])
	}
	if !strings.Contains(trapErr.Error(), "src/app.rs:42") {
		t.Fatalf("TrapError.Error() = %q, want substring src/app.rs:42", trapErr.Error())
	}
	t.Logf("PASS: DWARF trap trace:\n%s", trapErr.Error())
}

func TestPerfMapAndJitDumpEmission(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(buildDWARFTrappingModule("src/app.rs", 42))
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()

	// Ensure code is materialized by instantiating once.
	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	dir := t.TempDir()
	mapPath := filepath.Join(dir, "perf-test.map")
	if err := mod.Compiled().EmitPerfMap(mapPath); err != nil {
		t.Fatalf("EmitPerfMap: %v", err)
	}
	mapBytes, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mapBytes), "wasm::boom") {
		t.Fatalf("perf map missing wasm::boom:\n%s", string(mapBytes))
	}

	dumpPath, err := mod.Compiled().WritePerfJitDump(dir)
	if err != nil {
		t.Fatalf("WritePerfJitDump: %v", err)
	}
	dumpBytes, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(dumpBytes) < 40+56 {
		t.Fatalf("jitdump too short: %d bytes", len(dumpBytes))
	}
	if magic := binary.LittleEndian.Uint32(dumpBytes[0:4]); magic != 0x4A695444 {
		t.Fatalf("jitdump magic = %#x, want 0x4A695444", magic)
	}
	if ver := binary.LittleEndian.Uint32(dumpBytes[4:8]); ver != 1 {
		t.Fatalf("jitdump version = %d, want 1", ver)
	}
	if !bytes.Contains(dumpBytes, []byte("wasm::boom\x00")) {
		t.Fatalf("jitdump missing wasm::boom symbol record")
	}
	t.Logf("PASS: perf.map (%d B) + jitdump (%d B) verified", len(mapBytes), len(dumpBytes))
}

func TestDWARFEdgeCasesAndCleanup(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	// 1. Address past DW_LNE_end_sequence (pc=64) must return ok=false.
	mod, err := rt.Compile(buildDWARFTrappingModule("src/app.rs", 42))
	if err != nil {
		t.Fatal(err)
	}
	c := mod.Compiled()
	if _, _, _, ok := c.LookupSourceLocation(0); !ok {
		t.Fatalf("expected pc=0 hit")
	}
	if file, line, _, ok := c.LookupSourceLocation(64); ok {
		t.Fatalf("expected pc=64 (at end_sequence) miss, got %s:%d", file, line)
	}
	if file, line, _, ok := c.LookupSourceLocation(9999); ok {
		t.Fatalf("expected pc=9999 miss, got %s:%d", file, line)
	}

	// 2. Closing Compiled must remove its entry from dwarfRegistry (no leak).
	if err := mod.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := c.LookupSourceLocation(0); ok {
		t.Fatalf("expected LookupSourceLocation after Close() to return false")
	}

	// 3. Malformed/truncated DWARF sections must not panic.
	typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
	body := []byte{0x00, 0x0b}
	codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
	corrupt := wasmtest.Module(
		typeSec, funcSec, codeSec,
		customSection(".debug_abbrev", []byte{0xff, 0xff}),
		customSection(".debug_info", []byte{0x01, 0x02, 0x03}),
		customSection(".debug_line", []byte{0xde, 0xad, 0xbe, 0xef}),
	)
	mod2, err := rt.Compile(corrupt)
	if err != nil {
		t.Fatalf("compile with corrupt DWARF failed: %v", err)
	}
	defer mod2.Close()
	if _, _, _, ok := mod2.Compiled().LookupSourceLocation(0); ok {
		t.Fatalf("expected corrupt DWARF lookup to return false")
	}
}

func BenchmarkExtractDWARFNoDebug(b *testing.B) {
	typeSec := wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, nil)))
	funcSec := wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0)))
	body := []byte{0x00, 0x0b}
	codeSec := wasmtest.Section(10, wasmtest.Vec(append([]byte{byte(len(body))}, body...)))
	raw := wasmtest.Module(typeSec, funcSec, codeSec)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ds := extractDWARFSections(raw); ds != nil {
			b.Fatal("unexpected DWARF")
		}
	}
}

func BenchmarkDWARFLookup(b *testing.B) {
	rt := NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildDWARFTrappingModule("src/app.rs", 42))
	if err != nil {
		b.Fatal(err)
	}
	defer mod.Close()
	c := mod.Compiled()
	_, _, _, _ = c.LookupSourceLocation(0) // warm lazy index
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _, ok := c.LookupSourceLocation(4)
		if !ok {
			b.Fatal("miss")
		}
	}
}
