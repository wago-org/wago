#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Add a floating-store rejection fact to the existing loop handoff."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
overlay = {}
def edit(name, changes):
    source = root / name
    text = source.read_text()
    for old, new in changes:
        assert text.count(old) == 1, (old, text.count(old))
        text = text.replace(old, new, 1)
    out = Path('/tmp/wago-loop-float-' + source.name)
    out.write_text(text)
    overlay[str(source)] = str(out)

edit('src/core/compiler/backend/railshot/arm64/aaa_hot_control.go', [
    ('\tsignedShift   bool\n\tcomplete      bool', '\tsignedShift   bool\n    floatStore bool\n\tcomplete      bool'),
    ('\t\t\t\tif op == 0x36 && facts.stores < 2 {\n\t\t\t\t\tfacts.stores++\n\t\t\t\t}',
     '\t\t\t\tif op == 0x36 && facts.stores < 2 {\n\t\t\t\t\tfacts.stores++\n\t\t\t\t}\n                if op == 0x38 || op == 0x39 { facts.floatStore = true }'),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go', [
    ('\t\t\t\t\tf.emitFloatMapLoop(r)', '\t\t\t\t\tif !recipeFacts.complete || recipeFacts.floatStore { f.emitFloatMapLoop(r) }'),
])
Path('/tmp/wago-loop-float-overlay.json').write_text(json.dumps({'Replace': overlay}))
