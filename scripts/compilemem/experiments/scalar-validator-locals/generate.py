#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Use all preallocated scalar-validator local entries for medium bodies."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/wasm/aaa_00_aaa_hot_validate_bytebacked.go'
text = source.read_text()
old = '''		localLimit := uint64(32)
		if len(body.body) >= 128 {
			localLimit = uint64(len(localStorage))
		}
		scalarLocals = v.scalarRunLocals(localStorage[:min(localLimit, v.localCount)])'''
new = '''		scalarLocals = v.scalarRunLocals(localStorage[:min(uint64(len(localStorage)), v.localCount)])'''
assert text.count(old) == 1
out = Path('/tmp/wago-scalar-validator-locals.go')
out.write_text(text.replace(old, new))
Path('/tmp/wago-scalar-validator-locals-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
