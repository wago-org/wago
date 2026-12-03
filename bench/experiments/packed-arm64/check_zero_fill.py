# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Check large zero fills on anonymous memory and private file-backed initializers."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile


def check(adapter, directory, initialized, bounded_memory=False):
    # Adjacent segments qualify for a private initializer mapping on Linux ARM64.
    segments = "".join(
        f'(data (i32.const {8192 + i * 1024}) "{"A" * 1024}")\n'
        for i in range(192) if initialized
    )
    source = directory / "fill.wat"
    module = directory / "fill.wasm"
    source.write_text(f"""(module (memory (export "memory") 8 8)
      {segments}
      (func (export "fill") (param $length i32) (result i32)
        (i32.store8 (i32.const 4096) (i32.const 93))
        (i32.store8 (i32.const 331777) (i32.const 71))
        (i32.store8 (i32.const 32768) (i32.const 55))
        (memory.fill (i32.const 4097) (i32.const 0) (local.get $length))
        (i32.add (i32.add (i32.load8_u (i32.const 4096)) (i32.load8_u (i32.const 331777)))
                 (i32.or (i32.load8_u (i32.const 32768)) (i32.load8_u (i32.const 12288))))))""")
    subprocess.run(["wat2wasm", source, "-o", module], check=True)
    workload = {
        "abi": "core", "export": "fill", "args": [327680], "reset": "fresh_instance_per_sample",
        "oracle": {"kind": "exact_u64", "expected": [164],
                   "memory": [{"offset": pos, "hex": "00"} for pos in (4097, 8192, 24577, 331776)]},
    }
    prepare = {"workload": workload, "profile": "timing", "artifact": str(module),
               "artifact_sha256": hashlib.sha256(module.read_bytes()).hexdigest()}
    request = directory / "prepare.json"
    request.write_text(json.dumps({"version": 1, "method": "prepare", "prepare": prepare}))
    command = [sys.executable, str(Path(__file__).with_name("run.py"))]
    if bounded_memory:
        command.append("--bounded-memory")
    result = subprocess.run([*command, adapter, request, "instantiate"], capture_output=True, text=True)
    if result.returncode:
        raise RuntimeError(result.stderr or result.stdout)
    replies = [json.loads(line) for line in result.stdout.splitlines()]
    if len(replies) != 2 or any(row["status"] != "ok" for row in replies):
        raise ValueError(replies)
    samples = replies[1]["samples"]
    if len(samples) != 3 or not all(sample["verified"] for sample in samples):
        raise ValueError(samples)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bounded-memory", action="store_true")
    parser.add_argument("adapter", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as folder:
        for initialized in (False, True):
            check(args.adapter.resolve(), Path(folder), initialized, args.bounded_memory)
