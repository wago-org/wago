#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate a temporary overlay gating host-call type eligibility checks."""
import json
from pathlib import Path

source = (Path(__file__).resolve().parents[4] /
          'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go')
text = source.read_text()
start = text.index('\tfor _, typ := range ft.Params {', text.index('f.dynamicHostFast ='))
end = text.index('\n\tf.syncHostSlots =', start)
checks = text[start:end]
assert checks.count('f.dynamicHostFast = false') == 3
replacement = '\tif f.dynamicHostFast {\n' + ''.join(
    '\t' + line + '\n' for line in checks.splitlines()
) + '\t}'
output = Path('/tmp/wago-host-type-gate.go')
output.write_text(text[:start] + replacement + text[end:])
Path('/tmp/wago-host-type-gate-overlay.json').write_text(
    json.dumps({'Replace': {str(source): str(output)}})
)
