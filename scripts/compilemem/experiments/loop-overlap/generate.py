#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Instrument existing ARM64 loop lookaheads without collecting new summaries."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
scanner = root / 'src/core/compiler/backend/railshot/arm64/aaa_hot_control.go'
control = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go'
replacements = {}
s = scanner.read_text()
old = '''\tstart := r.Offset()
\tbase := len(dst)
'''
new = '''\tstart := r.Offset()
    defer func() {
        println("WAGO_LOOP_SPAN", start, r.Offset(), setLocals != nil, uses != nil)
    }()
\tbase := len(dst)
'''
assert s.count(old) == 1
out = Path('/tmp/wago-loop-overlap-scan.go')
out.write_text(s.replace(old, new, 1))
replacements[str(scanner)] = str(out)
s = control.read_text()
for call in ('''\t\t\tsets, hasCall := scanLoopSetLocals(r, f.classifier, modified[:0], nil)''',
             '''\t\tsetLocals, hasCall := scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect)'''):
    assert s.count(call) == 1
    indent = call[:len(call)-len(call.lstrip())]
    marker = indent + 'println("WAGO_LOOP_OWNER", f.traceFuncIdx, f.inlineDepth, f.localBase, f.tracePCBase)\n'
    s = s.replace(call, marker + call, 1)
out = Path('/tmp/wago-loop-overlap-control.go')
out.write_text(s)
replacements[str(control)] = str(out)
compile_source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go'
s = compile_source.read_text()
old = '\tdefer sc.finishCompileAttempt(m, funcIdx, &err)'
assert s.count(old) == 1
out = Path('/tmp/wago-loop-overlap-compile.go')
out.write_text(s.replace(old, '\tprintln("WAGO_LOOP_ATTEMPT", funcIdx)\n' + old, 1))
replacements[str(compile_source)] = str(out)
Path('/tmp/wago-loop-overlap-overlay.json').write_text(json.dumps({'Replace': replacements}))
