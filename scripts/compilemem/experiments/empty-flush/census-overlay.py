#!/usr/bin/env python3
"""Count empty and nonempty operand flushes in one-worker compilation."""
import json
from pathlib import Path

root = Path(__file__).resolve().parents[4]
files = {}
control = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go'
text = control.read_text()
old = 'func (f *fn) flush() {'
new = '''var emptyFlushCount, otherFlushCount uint64
func (f *fn) flush() {
    if f.s.head.prev == sentinelNodeID { emptyFlushCount++ } else { otherFlushCount++ }'''
assert text.count(old) == 1
out = Path('/tmp/wago-empty-flush-census-control.go')
out.write_text(text.replace(old, new, 1))
files[str(control)] = str(out)
driver = root / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go'
text = driver.read_text()
old = 'func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {'
new = old + '\n    defer func() { println("WAGO_EMPTY_FLUSH", emptyFlushCount, otherFlushCount) }()'
assert text.count(old) == 1
out = Path('/tmp/wago-empty-flush-census-compile.go')
out.write_text(text.replace(old, new, 1))
files[str(driver)] = str(out)
Path('/tmp/wago-empty-flush-census-overlay.json').write_text(json.dumps({'Replace': files}))
