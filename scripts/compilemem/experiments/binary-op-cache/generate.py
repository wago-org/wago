#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype carrying the binary opcode through existing ARM64 lowering."""
import json
import argparse
import re
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument('--assert-invariant', action='store_true')
args = parser.parse_args()
root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_emit.go'
text = source.read_text()
start = text.index('func (f *fn) condenseBinary(node *elem, dest Reg) Reg {')
end = text.index('// tryThreeOperandLocalSink', start)
body = text[start:end]
assert body.count('node.deferredOp()') == 16, body.count('node.deferredOp()')
body = body.replace('node.deferredOp()', 'operation')
body = body.replace('func (f *fn) condenseBinary(node *elem, dest Reg) Reg {',
                    'func (f *fn) condenseBinary(node *elem, dest Reg) Reg {\n\toperation := node.deferredOp()', 1)
suffix = '-checked' if args.assert_invariant else ''
if args.assert_invariant:
    declaration, rest = body.split('\n\toperation := node.deferredOp()', 1)
    rest = re.sub(r'\boperation\b', 'checkedBinaryOp(node, operation)', rest)
    body = '''func checkedBinaryOp(node *elem, cached wOp) wOp {
	if node.deferredOp() != cached {
		panic("binary lowering changed the parent operation")
	}
	return cached
}

''' + declaration + '\n\toperation := node.deferredOp()' + rest
out = Path(f'/tmp/wago-binary-op-cache{suffix}-emit.go')
out.write_text(text[:start] + body + text[end:])
Path(f'/tmp/wago-binary-op-cache{suffix}-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
