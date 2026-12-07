#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Count loop-constant prefilter inputs, outside any timing measurement."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_native_loop_const.go'
text = source.read_text()
old = '''	n := len(f.a.B) &^ 3
	if n > 64<<10 || !hasNativeLoopConstCandidate(f.a.B[:n]) {
		return
	}'''
new = '''	n := len(f.a.B) &^ 3
    if n <= 64<<10 {
        movks := 0
        for at := 0; at < n; at += 4 {
            w := rdWord(f.a.B, at)
            if w&0x7f800000 == 0x72800000 { movks++ }
        }
        candidate := hasNativeLoopConstCandidate(f.a.B[:n])
        println("WAGO_NATIVE_CONST", n, movks, candidate)
        if !candidate { return }
    } else { return }'''
assert text.count(old) == 1
out = Path('/tmp/wago-native-constant-census.go')
out.write_text(text.replace(old, new))
Path('/tmp/wago-native-constant-census-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
