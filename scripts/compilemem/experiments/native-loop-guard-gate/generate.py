#!/usr/bin/env python3
"""Group the existing guard-mode admission for three native loop planners."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go'
text = source.read_text()
for args in ('internalOff', ''):
    indent = '\t\t' if args else '\t'
    old = ''.join(f'{indent}f.{name}({args})\n' for name in
                  ('finalizeNativeLoopConsts', 'finalizeAffineBoundsLoops', 'finalizeScalarLoopUnroll'))
    new = (f'{indent}if !f.guardMode {{\n' +
           ''.join(f'{indent}\tf.{name}({args})\n' for name in
                   ('finalizeNativeLoopConsts', 'finalizeAffineBoundsLoops', 'finalizeScalarLoopUnroll')) +
           f'{indent}}}\n')
    assert text.count(old) == 1, (args, text.count(old))
    text = text.replace(old, new, 1)
out = Path('/tmp/wago-native-loop-guard-gate-compile.go')
out.write_text(text)
Path('/tmp/wago-native-loop-guard-gate-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
