#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Count repeated top IDs at ordinary stack.back calls in serial compiles."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
overlay = {}
def edit(name, changes):
    p = root / name
    s = p.read_text()
    for before, after in changes:
        assert s.count(before) == 1, (before, s.count(before))
        s = s.replace(before, after, 1)
    out = Path('/tmp/wago-stack-top-census-' + p.name)
    out.write_text(s)
    overlay[str(p)] = str(out)
edit('src/core/compiler/backend/railshot/arm64/stack.go', [
    ('type stack struct {', 'type stack struct {\n    censusLastBack nodeID'),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_stack.go', [
    ('func (s *stack) initSentinel() {', 'func (s *stack) initSentinel() {\n    s.censusLastBack = nilNodeID'),
    ('''func (s *stack) back() *elem {
\tif s.head.prev == sentinelNodeID {
\t\treturn nil
\t}
\treturn s.node(s.head.prev)
}''', '''var censusBackTotal, censusBackNonempty, censusBackSame uint64
func (s *stack) back() *elem {
    censusBackTotal++
\tif s.head.prev == sentinelNodeID {
\t\treturn nil
\t}
    censusBackNonempty++
    if s.censusLastBack == s.head.prev { censusBackSame++ }
    s.censusLastBack = s.head.prev
\treturn s.node(s.head.prev)
}'''),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go', [
    ('func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {',
     'func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {\n    defer func() { println("WAGO_STACK_BACK", censusBackTotal, censusBackNonempty, censusBackSame) }()'),
])
Path('/tmp/wago-stack-top-census-overlay.json').write_text(json.dumps({'Replace': overlay}))
