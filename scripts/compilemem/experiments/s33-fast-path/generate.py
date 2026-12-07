#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Prototype single-byte signed-33 decoding in both Wasm readers."""
import json
from pathlib import Path

root = Path("src/core/compiler/wasm").resolve()
out = Path("/tmp/wago-s33-fast-path")
out.mkdir(exist_ok=True)
replacements = {}
for name, typ, method, slow in (
    ("aaa_00_aaa_hot_reader_export.go", "Reader", "S33", "leb128"),
    ("reader.go", "reader", "s33", "leb"),
):
    source = root / name
    text = source.read_text()
    spaces = "  " if typ == "reader" else " "
    old = f"func (r *{typ}) {method}() (int64, error){spaces}{{ v, err := r.{slow}(true, 33); return int64(v), err }}"
    new = f'''func (r *{typ}) {method}() (int64, error) {{
    if r.pos < len(r.data) {{
        if b := r.data[r.pos]; b < 0x80 {{
            r.pos++
            value := int64(b)
            if b & 0x40 != 0 {{ value |= ^int64(0x7f) }}
            return value, nil
        }}
    }}
    v, err := r.{slow}(true, 33)
    return int64(v), err
}}'''
    if text.count(old) != 1:
        raise ValueError(f"{name}: source shape changed")
    target = out / name
    target.write_text(text.replace(old, new, 1))
    replacements[str(source)] = str(target)
(out / "overlay.json").write_text(json.dumps({"Replace": replacements}))
test_source = root / "leb128_regression_test.go"
test_target = out / "leb128_regression_test.go"
test_target.write_text(test_source.read_text() + '''
func TestS33FastMatchesSlow(t *testing.T) {
    samples := [][]byte{nil, {0x80}, {0x80, 0x80, 0x80, 0x80, 0x10},
        {0xff, 0xff, 0xff, 0xff, 0x5f}, {0xff, 0xff, 0xff, 0xff, 0x0f}}
    for b := 0; b < 256; b++ { samples = append(samples, []byte{byte(b), 0x01}) }
    for _, data := range samples {
        fast, slow := ReaderFrom(data), ReaderFrom(data)
        got, gotErr := fast.S33()
        value, wantErr := slow.leb128(true, 33)
        if got != int64(value) || fast.pos != slow.pos || (gotErr == nil) != (wantErr == nil) ||
            gotErr != nil && gotErr.Error() != wantErr.Error() {
            t.Fatalf("exported %x: got %d/%v at %d, want %d/%v at %d", data, got, gotErr, fast.pos, int64(value), wantErr, slow.pos)
        }
        a, b := newReader(data), newReader(data)
        got, gotErr = a.s33()
        value, wantErr = b.leb(true, 33)
        if got != int64(value) || a.pos != b.pos || (gotErr == nil) != (wantErr == nil) ||
            gotErr != nil && gotErr.Error() != wantErr.Error() {
            t.Fatalf("internal %x: got %d/%v at %d, want %d/%v at %d", data, got, gotErr, a.pos, int64(value), wantErr, b.pos)
        }
    }
}
''')
replacements[str(test_source)] = str(test_target)
(out / "tests-overlay.json").write_text(json.dumps({"Replace": replacements}))
