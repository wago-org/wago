#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Instrument first unsupported opcode in shared scalar admission."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
replace = {}

def edit(name, pairs):
    path = root / name
    source = path.read_text()
    for old, new in pairs:
        assert source.count(old) == 1, (path, old, source.count(old))
        source = source.replace(old, new, 1)
    output = Path('/tmp/wago-scalar-reject-' + path.name)
    output.write_text(source)
    replace[str(path)] = str(output)

edit('src/core/compiler/backend/railshot/shared/scalar.go', [
    ('// ScalarSummary is admission metadata', '''var scalarRejectOpcode [256]uint64
func ReportScalarRejectOpcodes() {
    for op, count := range scalarRejectOpcode {
        if count != 0 { println("WAGO_SCALAR_REJECT", op, count) }
    }
}

// ScalarSummary is admission metadata'''),
    ('''			if _, _, ok := ScalarOpcode(op); !ok {
				return s
			}''', '''			if _, _, ok := ScalarOpcode(op); !ok {
                scalarRejectOpcode[op]++
				return s
			}'''),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go', [
    ('func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {',
     '''var scalarHintCensus [64]uint64
func reportScalarHintCensus() {
    for mask, count := range scalarHintCensus {
        if count != 0 { println("WAGO_SCALAR_HINT", mask, count) }
    }
}
func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {
    defer reportScalarHintCensus()
    defer shared.ReportScalarRejectOpcodes()'''),
    ('''if !hints.flags.has(hintHasCall | hintHasLoop | hintTouchesMemory | hintHasFloatConst | hintUsesBulkMem | hintMutatesTable) {''',
     '''mask := 0
    if hints.flags.has(hintHasCall) { mask |= 1 }
    if hints.flags.has(hintHasLoop) { mask |= 2 }
    if hints.flags.has(hintTouchesMemory) { mask |= 4 }
    if hints.flags.has(hintHasFloatConst) { mask |= 8 }
    if hints.flags.has(hintUsesBulkMem) { mask |= 16 }
    if hints.flags.has(hintMutatesTable) { mask |= 32 }
    scalarHintCensus[mask]++
	if !hints.flags.has(hintHasCall | hintHasLoop | hintTouchesMemory | hintHasFloatConst | hintUsesBulkMem | hintMutatesTable) {'''),
])
Path('/tmp/wago-scalar-reject-overlay.json').write_text(json.dumps({'Replace': replace}))
