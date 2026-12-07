#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Count relocation directions without changing fixup behavior."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_call.go'
text = source.read_text()
old = '''	t.data = append(t.data, relocs...)
	t.offsets[index+1] = uint32(len(t.data))'''
new = '''    for _, r := range relocs {
        println("WAGO_CALL_RELOC", index, r.target, r.internal, r.gcObject, r.tail)
    }
	t.data = append(t.data, relocs...)
	t.offsets[index+1] = uint32(len(t.data))'''
assert text.count(old) == 1
out = Path('/tmp/wago-backward-call-census.go')
out.write_text(text.replace(old, new))
driver = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go'
text = driver.read_text()
old = '''			if !relocs.appendFunction(i, rl) {'''
new = '''            if len(rl) != 0 { println("WAGO_CALL_FN", i, sc.directPreparedBounded, policy.CompactNative, streamingImage) }
			if !relocs.appendFunction(i, rl) {'''
assert text.count(old) == 1
driver_out = Path('/tmp/wago-backward-call-census-compile.go')
driver_out.write_text(text.replace(old, new))
Path('/tmp/wago-backward-call-census-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out), str(driver): str(driver_out)}}))
