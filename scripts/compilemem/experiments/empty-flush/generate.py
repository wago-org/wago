#!/usr/bin/env python3
"""Prototype a state-equivalent empty operand flush fast path."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
source = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go'
text = source.read_text()
old = '''	f.invalidateBoundsCert()   // bounds facts are valid only within a straight-line region
	roots := f.rootsBottomToTop()'''
new = '''	f.invalidateBoundsCert()   // bounds facts are valid only within a straight-line region
	if !regallocCheckEnabled && f.s.head.prev == sentinelNodeID {
		sc := f.scratchState()
		sc.tmpRoots = sc.tmpRoots[:0]
		sc.tmpFlushTypes = sc.tmpFlushTypes[:0]
		sc.tmpTypes = sc.tmpTypes[:0]
		if f.tracksGCFrameRoots() { sc.tmpGCRoots = sc.tmpGCRoots[:0] }
		f.setDepthTypesWithGCRoots(nil, nil)
		return
	}
	roots := f.rootsBottomToTop()'''
assert text.count(old) == 1
out = Path('/tmp/wago-empty-flush-control.go')
out.write_text(text.replace(old, new, 1))
Path('/tmp/wago-empty-flush-overlay.json').write_text(json.dumps({'Replace': {str(source): str(out)}}))
