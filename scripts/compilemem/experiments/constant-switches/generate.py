#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Create a diagnostic overlay that fixes simple ARM64 switches to defaults.

This intentionally removes nondefault environment behavior. It is only an
ablation to estimate the effect of specialization, not a production candidate.
"""
import json
from pathlib import Path
import re
import tempfile

root = Path(__file__).resolve().parents[4]
package = root / 'src/core/compiler/backend/railshot/arm64'
out = Path(tempfile.mkdtemp(prefix='wago-constant-switches-'))
pattern = re.compile(r'(?m)^var\s+(\w+)\s*=\s*os\.Getenv\("(WAGO_[A-Z0-9_]+)"\)\s*(!=|==)\s*"([01])"(?=\s*(?://[^\n]*)?$)')
sources = [p for p in package.glob('*.go') if not p.name.endswith('_test.go')]
names = {match.group(1) for source in sources for match in pattern.finditer(source.read_text())}
replace = {}
count = 0
for source in sources:
    original = source.read_text()
    def fold(match):
        global count
        count += 1
        name, _, op, _ = match.groups()
        return (f'const {name} = {"true" if op == "!=" else "false"}\n'
                f'var diagnosticDefault_{name} = {name}')
    changed = pattern.sub(fold, original)
    for name in names:
        changed = re.sub(r'&' + re.escape(name) + r'\b', '&diagnosticDefault_' + name, changed)
    if changed == original:
        continue
    if 'os.' not in changed:
        changed = re.sub(r'(?m)^import "os"\n', '', changed)
        changed = re.sub(r'(?m)^\s*"os"\s*\n', '', changed)
    output = out / source.name
    output.write_text(changed)
    replace[str(source)] = str(output)
overlay = out / 'overlay.json'
overlay.write_text(json.dumps({'Replace': replace}, indent=2) + '\n')
print(f'{count} declarations in {len(replace)} files; overlay {overlay}')
