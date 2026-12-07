#!/usr/bin/env python3
"""Prototype carrying the binary opcode through existing ARM64 lowering."""
import json
from pathlib import Path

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
out = Path('/tmp/wago-binary-op-cache-emit.go')
out.write_text(text[:start] + body + text[end:])
Path('/tmp/wago-binary-op-cache-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
