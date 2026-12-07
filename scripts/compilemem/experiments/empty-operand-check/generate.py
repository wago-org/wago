#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Replace zero-depth walks with the operand stack's empty sentinel check."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
package = root / 'src/core/compiler/backend/railshot/arm64'
replacements = {}
count = 0
for source in package.glob('*.go'):
    if source.name.endswith('_test.go'):
        continue
    original = source.read_text()
    updated = original.replace('f.depth() != 0', 'f.s.head.prev != sentinelNodeID')
    updated = updated.replace('f.depth() == 0', 'f.s.head.prev == sentinelNodeID')
    if updated != original:
        count += original.count('f.depth() != 0') + original.count('f.depth() == 0')
        output = Path('/tmp/wago-empty-operand-' + source.name)
        output.write_text(updated)
        replacements[str(source)] = str(output)
assert count == 8, count
Path('/tmp/wago-empty-operand-overlay.json').write_text(json.dumps({'Replace': replacements}))
