#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Generate the many-function local-score storage stress modules."""

import argparse
import hashlib
import json
from pathlib import Path


def uleb(value):
    result = bytearray()
    while value >= 128:
        result.append((value & 127) | 128)
        value >>= 7
    result.append(value)
    return bytes(result)


def section(kind, payload):
    return bytes([kind]) + uleb(len(payload)) + payload


def module(mixed):
    count = 5000
    types = section(1, b"\x01\x60\x00\x00")
    functions = section(3, uleb(count) + bytes(count))
    unused = b"\x01\x40\x7f\x0b"  # 64 i32 locals; end
    read = b"\x01\x40\x7f\x20\x00\x1a\x0b"  # local.get 0; drop
    bodies = bytearray(uleb(count))
    for i in range(count):
        body = read if mixed and i >= count // 2 else unused
        bodies += uleb(len(body)) + body
    return b"\x00asm\x01\x00\x00\x00" + types + functions + section(10, bodies)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    manifest = []
    for name, mixed in (("many-unused-locals", False), ("mixed-local-functions", True)):
        path = (args.output / (name + ".wasm")).resolve()
        data = module(mixed)
        path.write_bytes(data)
        manifest.append({"id": "synthetic/" + name, "artifact": str(path), "sha256": hashlib.sha256(data).hexdigest()})
    (args.output / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")


if __name__ == "__main__":
    main()
