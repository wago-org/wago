#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Count opcodes entering ARM64's ordinary body driver, without timing it."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
replacements = {}
def edit(name, changes):
    source = root / name
    text = source.read_text()
    for old, new in changes:
        assert text.count(old) == 1, (old, text.count(old))
        text = text.replace(old, new, 1)
    out = Path('/tmp/wago-opcode-census-' + source.name)
    out.write_text(text)
    replacements[str(source)] = str(out)
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_driver.go', [
    ('// body walks the function', '''var opcodeCensus [256]uint64
func reportOpcodeCensus() {
    for op, count := range opcodeCensus {
        if count != 0 { println("WAGO_EMITTER_OP", op, count) }
    }
}

// body walks the function'''),
    ('''\t\top, err := r.Byte()
\t\tif err != nil {
\t\t\treturn err
\t\t}
\t\tf.branchHintUnlikely = false''', '''\t\top, err := r.Byte()
\t\tif err != nil {
\t\t\treturn err
\t\t}
        opcodeCensus[op]++
\t\tf.branchHintUnlikely = false'''),
    ('''\t\t_, _ = r.Byte()
\t\t// Pure integer opcodes preserve the frame-forwarding region.''', '''\t\t_, _ = r.Byte()
        opcodeCensus[op]++
\t\t// Pure integer opcodes preserve the frame-forwarding region.'''),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go', [
    ('func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {',
     'func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {\n    defer reportOpcodeCensus()'),
])
Path('/tmp/wago-opcode-census-overlay.json').write_text(json.dumps({'Replace': replacements}))
