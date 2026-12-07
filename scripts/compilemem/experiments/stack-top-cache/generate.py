#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype memoizing the last nonempty ARM64 operand-stack top."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
overlay = {}
def edit(name, changes):
    source = root / name
    text = source.read_text()
    for before, after in changes:
        assert text.count(before) == 1, (before, text.count(before))
        text = text.replace(before, after, 1)
    out = Path('/tmp/wago-stack-top-cache-' + source.name)
    out.write_text(text)
    overlay[str(source)] = str(out)
edit('src/core/compiler/backend/railshot/arm64/stack.go', [
    ('type stack struct {', 'type stack struct {\n    cachedBackID nodeID\n    cachedBack *elem'),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_stack.go', [
    ('func (s *stack) initSentinel() {', 'func (s *stack) initSentinel() {\n    s.cachedBackID, s.cachedBack = nilNodeID, nil'),
    ('func (s *stack) cacheInitialChunk() {', 'func (s *stack) cacheInitialChunk() {\n    s.cachedBackID, s.cachedBack = nilNodeID, nil'),
    ('''func (s *stack) back() *elem {
\tif s.head.prev == sentinelNodeID {
\t\treturn nil
\t}
\treturn s.node(s.head.prev)
}''', '''func (s *stack) back() *elem {
    id := s.head.prev
    if id == sentinelNodeID { return nil }
    if id == s.cachedBackID { return s.cachedBack }
    e := s.node(id)
    s.cachedBackID, s.cachedBack = id, e
    return e
}'''),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_hot_compile.go', [
    ('\tsc.stack.cacheInitialChunk()\n\tsc.stack.first = nil',
     '\tsc.stack.cacheInitialChunk()\n    sc.stack.cachedBackID, sc.stack.cachedBack = nilNodeID, nil\n\tsc.stack.first = nil'),
])
edit('src/core/compiler/backend/railshot/arm64/facts_arm64_test.go', [
    ('unsafe.Sizeof(stack{}), uintptr(56)', 'unsafe.Sizeof(stack{}), uintptr(72)'),
])
Path('/tmp/wago-stack-top-cache-overlay.json').write_text(json.dumps({'Replace': overlay}))
