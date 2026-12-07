#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype direct source-order runs over the existing ARM64 lowering."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_driver.go'
text = source.read_text()
start = text.index('\tcase 0x20: // local.get\n')
end = text.index('\tcase 0x21, 0x22: // local.set / local.tee', start)
local_body = text[start + len('\tcase 0x20: // local.get\n'):end]
assert local_body.count('\t\t\t\tbreak\n') == 1
local_body = local_body.replace('\t\t\t\tbreak\n', '\t\t\t\treturn nil\n', 1)
local_body = ''.join(line[1:] if line.startswith('\t') else line for line in local_body.splitlines(keepends=True))
local_function = 'func (f *fn) emitSourceLocalGet(r *wasm.Reader) error {\n' + local_body + '\treturn nil\n}\n\n'
text = text[:start] + '\tcase 0x20: // local.get\n\t\treturn f.emitSourceLocalGet(r)\n' + text[end:]
anchor = 'func (f *fn) emitPlainStep(r *wasm.Reader, op byte, allowRun bool) error {'
assert text.count(anchor) == 1
run = '''// This run does not cross a control/effect or active driver-state boundary.
func (f *fn) completeDirectSourceRun(r *wasm.Reader) error {
	if profileEnabled || regallocCheckEnabled || f.selectGroupEnd != 0 ||
		f.streamingReduction || f.storeFwd.valid || f.unreachable {
		return nil
	}
	for !f.s.rewindPending {
		op, ok := r.Peek()
		if !ok { return nil }
		operation, wide := shared.DecodePureIntegerOpcode(op)
		if op != 0x20 && op != 0x41 && op != 0x42 && operation == shared.IntNone { return nil }
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		_, _ = r.Byte()
		f.branchHintUnlikely = false
		f.wideReciprocalActive = op != 0x20
		switch op {
		case 0x20:
			if err := f.emitSourceLocalGet(r); err != nil { return err }
		case 0x41:
			v, err := r.I32(); if err != nil { return err }
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(v)})
		case 0x42:
			v, err := r.I64(); if err != nil { return err }
			f.pushValue(storage{kind: stConst, typ: mtI64, cval: v})
		default:
			f.emitIntegerValue(operation, wide)
		}
		f.wideReciprocalActive = false
		if f.storeFwd.valid || f.selectGroupEnd != 0 || f.streamingReduction || f.unreachable { return nil }
	}
	return nil
}

'''
text = text.replace(anchor, local_function + run + anchor, 1)
old = '''				err = f.emitPlainStep(r, op, true)
			}
		}
		f.wideReciprocalActive = false'''
new = '''				err = f.emitPlainStep(r, op, true)
				if err == nil && (op == 0x20 || op == 0x41 || op == 0x42) {
					err = f.completeDirectSourceRun(r)
				}
			}
		}
		f.wideReciprocalActive = false'''
assert text.count(old) == 1
text = text.replace(old, new, 1)
out = Path('/tmp/wago-direct-source-run-driver.go')
out.write_text(text)
Path('/tmp/wago-direct-source-run-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
