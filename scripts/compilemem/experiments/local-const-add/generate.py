#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate source-order lowering and focused-test overlays."""
import argparse
import json
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--out", type=Path, default=Path("/tmp"))
parser.add_argument("--precheck", action="store_true", help="peek for i32.const before calling the run helper")
args = parser.parse_args()
out = args.out.resolve()
out.mkdir(parents=True, exist_ok=True)

p=Path('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_driver.go').resolve()
s=p.read_text()
a='func (f *fn) emitPlainStep(r *wasm.Reader, op byte, allowRun bool) error {'
b='''// completeLocalConstAdd consumes a common source-order value sequence without
// revisiting the outer dispatcher. Unknown state and wider immediates fall back.
func (f *fn) completeLocalConstAdd(r *wasm.Reader) {
	if profileEnabled || regallocCheckEnabled || f.selectGroupEnd != 0 ||
		f.streamingReduction || f.storeFwd.valid || f.unreachable || f.s.rewindPending {
		return
	}
	start := r.Offset()
	scan := *r
	op, err := scan.Byte()
	if err != nil || op != 0x41 { return }
	imm, err := scan.Byte()
	if err != nil || imm >= 0x80 { return }
	afterConst := scan
	op, err = scan.Byte()
	if err != nil || op != 0x6a { return }
	*r = afterConst
	v := int32(imm)
	if imm&0x40 != 0 { v |= ^int32(0x7f) }
	f.wideReciprocalActive = true
	f.wasmPC = f.tracePCBase + uint32(start)
	f.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(v)})
	if f.s.rewindPending { return }
	*r = scan
	f.wasmPC = f.tracePCBase + uint32(start+2)
	f.emitIntegerValue(shared.IntAdd, false)
	f.completeIntegerRun(r)
}

''' + a
if s.count(a) != 1:
    raise ValueError("driver source no longer matches the expected shape")
s = s.replace(a, b, 1)
a='''		value.st.setGCRoot(f.gcFrameLocal(int(x)))
		f.applyFactsForLocal(value, int(x))
	case 0x21, 0x22: // local.set / local.tee
'''
b='''		value.st.setGCRoot(f.gcFrameLocal(int(x)))
		f.applyFactsForLocal(value, int(x))
		if allowRun { f.completeLocalConstAdd(r) }
	case 0x21, 0x22: // local.set / local.tee
'''
if args.precheck:
    b = b.replace("if allowRun { f.completeLocalConstAdd(r) }",
                  "if allowRun { if next, ok := r.Peek(); ok && next == 0x41 { f.completeLocalConstAdd(r) } }")
if s.count(a) != 1:
    raise ValueError("driver source no longer matches the expected shape")
s = s.replace(a, b, 1)
q = out / "wago-local-const-add-driver.go"
q.write_text(s)
(out / "wago-local-const-add-overlay.json").write_text(json.dumps({'Replace':{str(p):str(q)}}))

test_path = Path('src/core/compiler/backend/railshot/arm64/stack_arm64_test.go').resolve()
fragment = Path(__file__).with_name('stack-test.go.txt').read_text()
test_output = (out / "wago-local-const-add-stack-test.go")
test_output.write_text(test_path.read_text() + '\n' + fragment)
test_overlay = {'Replace': {str(p): str(q), str(test_path): str(test_output)}}
(out / "wago-local-const-add-tests-overlay.json").write_text(json.dumps(test_overlay))
