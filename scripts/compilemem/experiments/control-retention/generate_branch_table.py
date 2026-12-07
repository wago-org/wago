#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Create a large branch-table function followed by a large memory function."""
import argparse
import hashlib
import json
from pathlib import Path


def uleb(value):
    result = bytearray()
    while True:
        byte = value & 127
        value >>= 7
        result.append(byte | (128 if value else 0))
        if not value:
            return bytes(result)


def section(kind, payload):
    return bytes([kind]) + uleb(len(payload)) + payload


def vector(*items):
    return uleb(len(items)) + b''.join(items)


def code(body):
    return uleb(len(body)) + body


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('directory', type=Path)
    args = parser.parse_args()
    args.directory.mkdir(parents=True, exist_ok=True)
    branch = b'\x00\x02\x40\x20\x00\x0e' + uleb(70000) + b'\x00' * 70001 + b'\x0b\x0b'
    memory = b'\x00' + b'\x41\x00\x28\x02\x00\x1a' * 70000 + b'\x0b'
    module = (b'\0asm\x01\0\0\0' + section(1, vector(b'\x60\x01\x7f\x00')) +
              section(3, vector(b'\0', b'\0')) + section(5, vector(b'\0\x01')) +
              section(10, vector(code(branch), code(memory))))
    artifact = (args.directory / 'large-table-then-memory.wasm').resolve()
    artifact.write_bytes(module)
    manifest = [{'id': 'stress/large-table-then-memory', 'artifact': str(artifact),
                 'sha256': hashlib.sha256(module).hexdigest()}]
    (args.directory / 'manifest.json').write_text(json.dumps(manifest, indent=2) + '\n')


if __name__ == '__main__':
    main()
