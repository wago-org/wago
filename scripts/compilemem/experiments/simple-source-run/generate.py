#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Create an experimental ARM64 source-order operand-run overlay."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_driver.go'
text = source.read_text()
old = '''				err = f.emitPlainStep(r, op, true)
			}
		}
		f.wideReciprocalActive = false'''
new = '''				err = f.emitPlainStep(r, op, true)
				if err == nil && (op == 0x20 || op == 0x41 || op == 0x42) {
					err = f.completeSimpleSourceRun(r)
				}
			}
		}
		f.wideReciprocalActive = false'''
assert text.count(old) == 1
text = text.replace(old, new)
anchor = 'func (f *fn) emitPlainStep(r *wasm.Reader, op byte, allowRun bool) error {'
assert text.count(anchor) == 1
text = text.replace(anchor, '''// completeSimpleSourceRun leaves exceptional driver state to the normal loop.
func (f *fn) completeSimpleSourceRun(r *wasm.Reader) error {
	if profileEnabled || regallocCheckEnabled || f.selectGroupEnd != 0 ||
		f.streamingReduction || f.storeFwd.valid || f.unreachable {
		return nil
	}
	for !f.s.rewindPending {
		op, ok := r.Peek()
		if !ok { return nil }
		if op != 0x20 && op != 0x41 && op != 0x42 {
			operation, _ := shared.DecodePureIntegerOpcode(op)
			if operation == shared.IntNone { return nil }
		}
		f.wasmPC = f.tracePCBase + uint32(r.Offset())
		_, _ = r.Byte()
		f.branchHintUnlikely = false
		f.wideReciprocalActive = op != 0x20
		if err := f.emitPlainStep(r, op, false); err != nil { return err }
		f.wideReciprocalActive = false
		if f.storeFwd.valid || f.selectGroupEnd != 0 || f.streamingReduction || f.unreachable { return nil }
	}
	return nil
}

''' + anchor)
out = Path('/tmp/wago-simple-source-run-driver.go')
out.write_text(text)
Path('/tmp/wago-simple-source-run-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
