// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
	"os"
	"sort"

	wruntime "github.com/wago-org/wago/src/core/runtime"
)

func (c *Compiled) perfSymbols() ([]wruntime.PerfSymbol, error) {
	if c == nil {
		return nil, fmt.Errorf("wago: nil compiled module")
	}
	view := c.executionView()
	base, err := view.acquireCode()
	if err != nil {
		return nil, fmt.Errorf("wago: materialize code for perf symbols: %w", err)
	}
	defer view.releaseCode()

	type fnRange struct {
		localIdx int
		funcIdx  uint32
		off      int
		name     string
	}
	var ranges []fnRange
	for li, off := range view.Entry {
		if off < 0 {
			continue
		}
		fidx := uint32(view.NumImports + li)
		name := view.functionDisplayName(fidx)
		if name == "" {
			name = fmt.Sprintf("func[%d]", fidx)
		}
		ranges = append(ranges, fnRange{
			localIdx: li,
			funcIdx:  fidx,
			off:      off,
			name:     "wasm::" + name,
		})
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].off < ranges[j].off })

	totalLen := len(view.code)
	syms := make([]wruntime.PerfSymbol, 0, len(ranges))
	for i, r := range ranges {
		end := totalLen
		if i+1 < len(ranges) && ranges[i+1].off > r.off {
			end = ranges[i+1].off
		}
		if end <= r.off {
			end = r.off + 16
		}
		sz := uint64(end - r.off)
		var codeBytes []byte
		if r.off >= 0 && end <= len(view.code) {
			codeBytes = view.code[r.off:end]
		}
		sym := wruntime.PerfSymbol{
			Addr: base + uintptr(r.off),
			Size: sz,
			Name: r.name,
			Code: codeBytes,
		}
		if file, line, _, ok := view.lookupFuncSourceLocation(r.localIdx); ok {
			sym.DebugLines = []wruntime.PerfDebugLine{{
				Addr: sym.Addr,
				Line: line,
				File: file,
			}}
		}
		syms = append(syms, sym)
	}
	return syms, nil
}

// EmitPerfMap writes Linux `perf-<pid>.map` symbol entries for all compiled
// functions in c to path (or `/tmp/perf-<pid>.map` when path is empty).
func (c *Compiled) EmitPerfMap(path string) error {
	syms, err := c.perfSymbols()
	if err != nil {
		return err
	}
	return wruntime.AppendPerfMap(path, syms)
}

// WritePerfJitDump writes a Linux perf binary `jit-<pid>.dump` file in dir
// containing JITHEADER, JIT_CODE_DEBUG_INFO, and JIT_CODE_LOAD records for all
// compiled functions in c, returning the written file path.
func (c *Compiled) WritePerfJitDump(dir string) (string, error) {
	syms, err := c.perfSymbols()
	if err != nil {
		return "", err
	}
	w, err := wruntime.OpenPerfJitDump(dir)
	if err != nil {
		return "", err
	}
	for _, sym := range syms {
		if err := w.WriteSymbol(sym); err != nil {
			_ = w.Close()
			return "", err
		}
	}
	path := w.Path()
	if err := w.Close(); err != nil {
		return "", err
	}
	return path, nil
}

func maybeAutoEmitPerfSymbols(c *Compiled) {
	if c == nil {
		return
	}
	if os.Getenv("WAGO_PERF_MAP") == "1" {
		_ = c.EmitPerfMap("")
	}
	if dir := os.Getenv("WAGO_PERF_JITDUMP"); dir != "" {
		_, _ = c.WritePerfJitDump(dir)
	}
}

// EmitPerfMap writes Linux `perf-<pid>.map` symbol entries for m to path
// (defaulting to `/tmp/perf-<pid>.map` when path is empty).
func (m *Module) EmitPerfMap(path string) error {
	if m == nil {
		return fmt.Errorf("wago: nil module")
	}
	return m.Compiled().EmitPerfMap(path)
}

// WritePerfJitDump writes a Linux perf binary `jit-<pid>.dump` file in dir for m.
func (m *Module) WritePerfJitDump(dir string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("wago: nil module")
	}
	return m.Compiled().WritePerfJitDump(dir)
}

// LookupSourceLocation resolves a Wasm bytecode offset in m to guest DWARF
// source file, line, and column when embedded DWARF sections are present.
func (m *Module) LookupSourceLocation(wasmPC uint32) (file string, line int, column int, ok bool) {
	if m == nil {
		return "", 0, 0, false
	}
	return m.Compiled().LookupSourceLocation(wasmPC)
}
