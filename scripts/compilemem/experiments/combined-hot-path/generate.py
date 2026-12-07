#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Combine independent ARM64 hot-path prototypes without editing the tree."""
import json
from pathlib import Path
import subprocess
import sys

root = Path(__file__).resolve().parents[4]
experiments = root / 'scripts/compilemem/experiments'
for name in ('empty-operand-check', 'latch-entry-gate', 'binary-selector-gates'):
    subprocess.run([sys.executable, str(experiments / name / 'generate.py')], check=True)
replace = {}
for path in ('/tmp/wago-empty-operand-overlay.json', '/tmp/wago-latch-entry-gate-overlay.json',
             '/tmp/wago-binary-selector-gates-overlay.json'):
    for source, target in json.loads(Path(path).read_text())['Replace'].items():
        assert source not in replace, source
        replace[source] = target

emit = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_emit.go'
text = Path(replace[str(emit)]).read_text()
start = text.index('func (f *fn) condenseBinary(node *elem, dest Reg) Reg {')
end = text.index('// tryThreeOperandLocalSink', start)
body = text[start:end]
assert body.count('node.deferredOp()') >= 16
body = body.replace('node.deferredOp()', 'operation')
body = body.replace('func (f *fn) condenseBinary(node *elem, dest Reg) Reg {',
                    'func (f *fn) condenseBinary(node *elem, dest Reg) Reg {\n\toperation := node.deferredOp()', 1)
out = Path('/tmp/wago-combined-hot-emit.go')
out.write_text(text[:start] + body + text[end:])
replace[str(emit)] = str(out)

control = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go'
text = control.read_text()
declarations = '''	branchState := f.frameBranchState(&fr)
	entryState := f.frameEntryState(&fr)
	baseGCRoots := f.frameBaseGCRoots(&fr)
	paramGCRoots := f.frameParamGCRoots(&fr)
	resultGCRoots := f.frameResultGCRoots(&fr)
'''
assert text.count(declarations) == 1
text = text.replace(declarations, '', 1)
anchor = '''	if fr.isColdTupleLoopExit() && !f.unreachable {'''
assert text.count(anchor) == 1
text = text.replace(anchor, declarations + '\n' + anchor, 1)
out = Path('/tmp/wago-combined-hot-control.go')
out.write_text(text)
replace[str(control)] = str(out)
Path('/tmp/wago-combined-hot-overlay.json').write_text(json.dumps({'Replace': replace}))
