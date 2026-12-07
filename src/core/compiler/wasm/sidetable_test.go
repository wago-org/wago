// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildModuleSidetableLoopAndIf(t *testing.T) {
	// Function: (param i32) (result i32)
	//   block (result i32)
	//     loop
	//       local.get 0
	//       if
	//         local.get 0
	//         br 2        ;; forward to block end (arity 1)
	//       else
	//         br 1        ;; backedge to loop start (arity 0)
	//       end
	//     end
	//     i32.const 0
	//   end
	// end
	body := []byte{
		0x02, 0x7f, // block (result i32)
		0x03, 0x40, // loop
		0x20, 0x00, // local.get 0
		0x04, 0x40, // if
		0x20, 0x00, // local.get 0
		0x0c, 0x02, // br 2 (block)
		0x05,       // else
		0x0c, 0x01, // br 1 (loop)
		0x0b,       // end if
		0x0b,       // end loop
		0x41, 0x00, // i32.const 0
		0x0b, // end block
		0x0b, // end func
	}
	m := &Module{
		Types:     []RecType{ft([]ValType{I32}, []ValType{I32})},
		FuncTypes: []TypeIdx{{Index: 0}},
		Code:      []Func{{BodyBytes: body}},
	}
	st, err := BuildModuleSidetable(m)
	if err != nil {
		t.Fatalf("BuildModuleSidetable: %v", err)
	}
	if len(st.Spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(st.Spans))
	}
	if st.Spans[0].LoopCount != 1 {
		t.Fatalf("LoopCount = %d, want 1", st.Spans[0].LoopCount)
	}
	entries := st.ForFunc(0)
	if len(entries) != 4 {
		t.Fatalf("entries = %d, want 4 (%+v)", len(entries), entries)
	}
	// Entry 0: if -> else+1 (offset 13)
	if entries[0].Kind != SidetableIf || entries[0].TargetPC != 13 {
		t.Fatalf("entry 0 = %+v, want If->13", entries[0])
	}
	// Entry 1: br 2 -> block end (offset 20), arity 1
	if entries[1].Kind != SidetableBr || entries[1].TargetPC != 20 || entries[1].ValCount != 1 || entries[1].Flags&SidetableFlagBackedge != 0 {
		t.Fatalf("entry 1 = %+v, want Br->20 arity=1", entries[1])
	}
	// Entry 2: else -> end if (offset 16)
	if entries[2].Kind != SidetableElse || entries[2].TargetPC != 16 {
		t.Fatalf("entry 2 = %+v, want Else->16", entries[2])
	}
	// Entry 3: br 1 -> loop start (offset 4), backedge
	if entries[3].Kind != SidetableBr || entries[3].TargetPC != 4 || entries[3].Flags&SidetableFlagBackedge == 0 {
		t.Fatalf("entry 3 = %+v, want Br->4 backedge", entries[3])
	}
}

func TestBuildModuleSidetableCorpusLua(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "corpus", "workloads", "applications", "lua", "lua.wasm")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("lua.wasm not available: %v", err)
	}
	m, err := DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	st, err := BuildModuleSidetable(m)
	if err != nil {
		t.Fatalf("BuildModuleSidetable(lua): %v", err)
	}
	if len(st.Entries) == 0 {
		t.Fatalf("expected non-empty sidetable for lua.wasm")
	}
	t.Logf("lua.wasm: %d funcs, %d sidetable entries, %d bytes (%.1f%% of wasm)",
		len(st.Spans), len(st.Entries), st.StorageBytes(), 100*float64(st.StorageBytes())/float64(len(raw)))
}
