#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate memory-using functions for every one-byte signed i32 constant."""
import argparse
import pathlib

parser = argparse.ArgumentParser()
parser.add_argument("output", type=pathlib.Path)
parser.add_argument("--giant", action="store_true", help="generate one 70,000-update body")
args = parser.parse_args()


def uleb(value):
    out = bytearray()
    while True:
        byte = value & 0x7f
        value >>= 7
        out.append(byte | (0x80 if value else 0))
        if not value:
            return bytes(out)


def vector(items):
    return uleb(len(items)) + b"".join(items)


def section(ident, contents):
    return bytes([ident]) + uleb(len(contents)) + contents


function_type = b"\x60\x01\x7f\x01\x7f"  # (i32) -> i32
if args.giant:
    body = (bytes([0, 0x41, 0, 0x28, 2, 0, 0x1a]) +
            bytes([0x20, 0, 0x41, 7, 0x6a, 0x21, 0]) * 70000 +
            bytes([0x20, 0, 0x0b]))
    exports = [b"\x03run\x00\x00"]
    bodies = [uleb(len(body)) + body]
    functions = [b"\x00"]
else:
    functions = [b"\x00" for _ in range(128)]
    exports = []
    bodies = []
    for index, constant in enumerate(range(-64, 64)):
        name = f"f{index}".encode()
        exports.append(uleb(len(name)) + name + b"\x00" + uleb(index))
        # The load prevents the scalar-leaf path from bypassing the general backend.
        body = bytes([0, 0x41, 0, 0x28, 2, 0, 0x1a,
                      0x20, 0, 0x41, constant & 0x7f, 0x6a, 0x0b])
        bodies.append(uleb(len(body)) + body)
    # Store the result of the same source-order sequence before trapping.
    # The host checks that the store is visible despite the trap.
    functions.append(b"\x00")
    exports.append(b"\x06effect\x00" + uleb(128))
    body = bytes([0, 0x41, 0, 0x20, 0, 0x41, 7, 0x6a,
                  0x36, 2, 0, 0x00, 0x0b])
    bodies.append(uleb(len(body)) + body)
module = (b"\x00asm\x01\x00\x00\x00" + section(1, vector([function_type])) +
          section(3, vector(functions)) + section(5, vector([b"\x00\x01"])) +
          section(7, vector(exports)) + section(10, vector(bodies)))
args.output.write_bytes(module)
