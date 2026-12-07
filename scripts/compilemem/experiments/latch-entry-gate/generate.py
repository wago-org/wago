#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate a conservative counted-loop latch admission overlay."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_driver.go'
text = source.read_text()
old = '''if !forwarded && f.opt(optCountedLoopLatch) && !f.loopInterruptible() && (!f.usesCalls || f.inCallFreeLoop()) && len(f.ctrl) >= 2 && f.s.back() == nil {'''
new = '''if !forwarded && len(f.ctrl) >= 2 && f.ctrl[len(f.ctrl)-1].kind == cfLoop && f.opt(optCountedLoopLatch) && !f.loopInterruptible() && (!f.usesCalls || f.inCallFreeLoop()) && f.s.back() == nil {'''
assert text.count(old) == 1
out = Path('/tmp/wago-latch-entry-gate-driver.go')
out.write_text(text.replace(old, new))
Path('/tmp/wago-latch-entry-gate-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
