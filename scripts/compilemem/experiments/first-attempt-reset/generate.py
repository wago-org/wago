#!/usr/bin/env python3
"""Create a temporary overlay skipping reset of a fresh serial owner."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
changes = {}
def change(path, replacements):
    source = root / path
    text = source.read_text()
    for old, new in replacements:
        assert text.count(old) == 1, (old, text.count(old))
        text = text.replace(old, new, 1)
    output = Path('/tmp/wago-first-reset-' + source.name)
    output.write_text(text)
    changes[str(source)] = str(output)

change('src/core/compiler/backend/railshot/arm64/compile.go', [
    ('type scratch struct {', 'type scratch struct {\n    pristineSerial bool'),
])
change('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go', [
    ('sc := owner.prepare(serialStackArenaCap(m, allHints, inlineTargets, expandedLowering))',
     'sc := owner.prepare(serialStackArenaCap(m, allHints, inlineTargets, expandedLowering))\n        sc.pristineSerial = true'),
    ('\tsc.reset()\n\tsc.asm.DenseIdxDisp = hints.memOpCount() >= 8',
     '\tfirstAttempt := sc.pristineSerial\n    sc.pristineSerial = false\n    if !firstAttempt { sc.reset() }\n\tsc.asm.DenseIdxDisp = hints.memOpCount() >= 8'),
    ('\t*f = fn{}\n\tf.a, f.s, f.sc, f.m, f.ft = sc.asm, sc.stack, sc, m, ft',
     '\tif !firstAttempt { *f = fn{} }\n\tf.a, f.s, f.sc, f.m, f.ft = sc.asm, sc.stack, sc, m, ft'),
])
Path('/tmp/wago-first-reset-overlay.json').write_text(json.dumps({'Replace': changes}))
