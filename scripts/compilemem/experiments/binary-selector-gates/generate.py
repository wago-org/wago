#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Screen binary tree selectors using their existing opcode prerequisites."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_emit.go'
text = source.read_text()
changes = [
    ('''	if r := f.tryLinearIntegerTree(node, dest); r != regNone {
		return r
	}''', '''	if node.deferredOp() == opAdd || node.deferredOp() == opSub {
		if r := f.tryLinearIntegerTree(node, dest); r != regNone {
			return r
		}
	}'''),
    ('''	if r := f.tryInvertedLogical(node, left, right, dest); r != regNone {
		return r
	}''', '''	if op := node.deferredOp(); op == opAnd || op == opOr || op == opXor {
		if r := f.tryInvertedLogical(node, left, right, dest); r != regNone {
			return r
		}
	}'''),
    ('''	if r := f.tryShiftedRegisterALU(node, left, right, dest); r != regNone {
		return r
	}''', '''	if op := node.deferredOp(); op == opAdd || op == opSub || op == opAnd || op == opOr || op == opXor {
		if r := f.tryShiftedRegisterALU(node, left, right, dest); r != regNone {
			return r
		}
	}'''),
]
for old, new in changes:
    assert text.count(old) == 1, (old, text.count(old))
    text = text.replace(old, new, 1)
out = Path('/tmp/wago-binary-selector-gates.go')
out.write_text(text)
Path('/tmp/wago-binary-selector-gates-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
