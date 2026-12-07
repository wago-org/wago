#!/usr/bin/env python3
"""Try equivalent range checks in the ARM64 per-op frame-forwarding gate."""
import json
from pathlib import Path
root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_frame_load_forward.go'
text = source.read_text()
old = 'return frameForwardOpcodes[op>>6]>>(op&63)&1 != 0'
new = '''return op >= 0x41 && op <= 0xc4 ||
        op >= 0x20 && op <= 0x24 ||
        op >= 0x28 && op <= 0x3e ||
        op == 0x01 || op == 0x1a || op == 0x1b'''
assert text.count(old) == 1
out = Path('/tmp/wago-frame-forward-ranges.go')
out.write_text(text.replace(old, new, 1))
Path('/tmp/wago-frame-forward-ranges-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
