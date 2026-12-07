#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype an ARM64 startup fast path for absent WAGO environment flags."""
import json
from pathlib import Path
import re

root = Path(__file__).resolve().parents[4]
package = root / 'src/core/compiler/backend/railshot/arm64'
replace = {}
count = 0
pattern = re.compile(r'os\.Getenv\("(WAGO_[A-Z0-9_]+)"\)\s*(==|!=)\s*"([01])"')
for source in package.glob('*.go'):
    if source.name.endswith('_test.go'):
        continue
    text = source.read_text()
    lines = text.splitlines(keepends=True)
    for i, line in enumerate(lines):
        if not line.startswith('var '):
            continue
        def substitute(match):
            global count
            count += 1
            name, operator, value = match.groups()
            prefix = '!' if operator == '!=' else ''
            return f'{prefix}startupFlagEquals("{name}", "{value}")'
        lines[i] = pattern.sub(substitute, line)
    changed = ''.join(lines)
    if source.name == 'compile.go':
        changed += '''
// Experiment only: package initialization is sequential. If no WAGO-prefixed
// setting exists at startup, all known comparisons against 0 or 1 are false.
var startupWagoFlagsPresent = func() bool {
    for _, item := range os.Environ() {
        if len(item) >= 5 && item[:5] == "WAGO_" { return true }
    }
    return false
}()

//go:noinline
func startupFlagEquals(name, value string) bool {
    return startupWagoFlagsPresent && os.Getenv(name) == value
}
'''
    if changed == text:
        continue
    if 'os.' not in changed:
        changed = re.sub(r'(?m)^import "os"\n', '', changed)
        changed = re.sub(r'(?m)^\s*"os"\s*\n', '', changed)
    output = Path('/tmp/wago-startup-flags-' + source.name)
    output.write_text(changed)
    replace[str(source)] = str(output)
assert count > 100, count
Path('/tmp/wago-startup-flags-overlay.json').write_text(json.dumps({'Replace': replace}))
print('replaced', count, 'comparisons in', len(replace), 'files')
