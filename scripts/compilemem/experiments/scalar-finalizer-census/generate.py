#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Measure finalizer rewrites on admitted straight-line scalar functions."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go'
text = source.read_text()
old = '''\t\tif err := f.finalizePeepholes(internalOff); err != nil {
\t\t\treturn nil, nil, 0, err
\t\t}
'''
new = '''        eligibleCensus := f.scalarSummary.Eligible && !f.scalarSummary.HasIf && !f.compactNative() && f.a.IndexedReuseCount() == 0
        var censusBefore []byte
        if eligibleCensus { censusBefore = append([]byte(nil), f.a.B...) }
\t\tif err := f.finalizePeepholes(internalOff); err != nil {
\t\t\treturn nil, nil, 0, err
\t\t}
        if eligibleCensus { println("WAGO_SCALAR_FINALIZER", f.traceFuncIdx, f.scalarSummary.Nodes, f.nParams, f.nLocals, hostAdapter, f.frameElided, len(censusBefore), !bytes.Equal(censusBefore, f.a.B)) }
'''
assert text.count(old) == 1
out = Path('/tmp/wago-scalar-finalizer-compile.go')
out.write_text(text.replace(old, new, 1))
Path('/tmp/wago-scalar-finalizer-census-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
