#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype skipping native peepholes for a restricted scalar leaf."""
import json
from pathlib import Path
import sys

root = Path(__file__).resolve().parents[4]
replacements = {}

def edit(name, changes):
    source = root / name
    text = source.read_text()
    for before, after in changes:
        assert text.count(before) == 1, (source, before, text.count(before))
        text = text.replace(before, after, 1)
    if name.endswith('aaa_00_aaa_hot_compile.go') and '--audit' in sys.argv:
        before = '''		}
		f.finalizeNativeLoopConsts(internalOff)'''
        after = '''		} else {
            before := append([]byte(nil), f.a.B...)
            if err := f.finalizePeepholes(internalOff); err != nil { return nil, nil, 0, err }
            if !bytes.Equal(before, f.a.B) { panic("scalar bypass changed native image") }
            println("WAGO_SCALAR_BYPASS", f.traceFuncIdx)
		}
		f.finalizeNativeLoopConsts(internalOff)'''
        assert text.count(before) == 1
        text = text.replace(before, after, 1)
    prefix = '/tmp/wago-scalar-bypass-audit-' if '--audit' in sys.argv else '/tmp/wago-scalar-bypass-'
    output = Path(prefix + source.name)
    output.write_text(text)
    replacements[str(source)] = str(output)

edit('src/core/compiler/backend/railshot/shared/scalar.go', [
    ('Eligible, HasIf bool', 'Eligible, HasIf, HasCompare bool'),
    ('''			if _, _, ok := ScalarOpcode(op); !ok {
				return s
			}
			s.Nodes++''', '''			operation, _, ok := ScalarOpcode(op)
			if !ok {
				return s
			}
			if scalarCompare(operation) { s.HasCompare = true }
			s.Nodes++'''),
])
edit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go', [
    ('''		if err := f.finalizePeepholes(internalOff); err != nil {
			return nil, nil, 0, err
		}
		f.finalizeNativeLoopConsts(internalOff)''', '''		if !(f.scalarSummary.Eligible && !f.scalarSummary.HasIf && !f.scalarSummary.HasCompare &&
            f.frameElided && f.skipFence && !hostAdapter && !f.interruptible && f.phasePadWords == 0 &&
            len(modGlobals) == 0 && f.memSizeReg == regNone && !f.compactNative() &&
            !nativeFinalizerValidate && !diagnosticsEnabled && !profileEnabled && !regallocCheckEnabled &&
            f.a.IndexedReuseCount() == 0) {
			if err := f.finalizePeepholes(internalOff); err != nil {
				return nil, nil, 0, err
			}
		}
		f.finalizeNativeLoopConsts(internalOff)'''),
])
name = '/tmp/wago-scalar-bypass-audit-overlay.json' if '--audit' in sys.argv else '/tmp/wago-scalar-bypass-overlay.json'
Path(name).write_text(json.dumps({'Replace': replacements}))
