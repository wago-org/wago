# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[4];p=root/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_hints.go';s=p.read_text()
a='''\tdepth, loopDepth := 0, 0
\tuseLoopMask''';b='''\tdepth, loopDepth := 0, 0
    censusLoops := 0
    var censusWrites uint64
    censusOutside, censusWide := false, false
\tuseLoopMask''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tif depth == 0 {
\t\t\t\treturn subHasCall, op, nil
\t\t\t}''';b='''\t\t\tif depth == 0 {
                println("WAGO_FUNCTION_LOOP_WRITES", s.selfIdx, censusLoops, censusOutside, censusWide, censusWrites)
\t\t\t\treturn subHasCall, op, nil
\t\t\t}''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tcase 0x03:
\t\t\t\ts.h.flags.set(hintHasLoop)''';b='''\t\t\tcase 0x03:
                censusLoops++
\t\t\t\ts.h.flags.set(hintHasLoop)''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tcurIndex = idx
\t\t\tif int(idx) < s.nLocals {''';b='''\t\t\tcurIndex = idx
            if op != 0x20 {
                if loopDepth == 0 { censusOutside = true }
                if idx >= 64 { censusWide = true } else { censusWrites |= uint64(1) << idx }
            }
\t\t\tif int(idx) < s.nLocals {''';assert s.count(a)==1;s=s.replace(a,b,1)
q=Path('/tmp/wago-single-loop-census-hints.go');q.write_text(s);mapping={str(p):str(q)}
p=root/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go';s=p.read_text();a='''\t\tsetLocals, hasCall := scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect)
''';b=a+'''        if setLocals != nil {
            var censusMask uint64
            censusWide := false
            for _, local := range setLocals[base:] { if local >= 64 { censusWide = true } else { censusMask |= uint64(1) << local } }
            println("WAGO_LOOP_SCAN_WRITES", f.traceFuncIdx, f.inlineDepth, f.localBase, censusMask, censusWide, hasCall, collect != nil, uses.mask)
        }
''';assert s.count(a)==1;s=s.replace(a,b,1);q=Path('/tmp/wago-single-loop-census-control.go');q.write_text(s);mapping[str(p)]=str(q)
Path('/tmp/wago-single-loop-census-overlay.json').write_text(json.dumps({'Replace':mapping}))
