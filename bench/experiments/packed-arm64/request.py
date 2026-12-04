# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Encode a wasmbench prepare request for the packed core reactor."""
import argparse
import json
from pathlib import Path
import struct
import sys


def text(value):
    encoded = value.encode("utf-8")
    return struct.pack("<I", len(encoded)) + encoded


def words(values):
    parts = [struct.pack("<I", len(values))]
    for value in values:
        number = int(value)
        if number < -(1 << 63) or number >= (1 << 64):
            raise ValueError("integer argument or result exceeds one Wasm word")
        parts.append(struct.pack("<Q", number % (1 << 64)))
    return b"".join(parts)


def encode(message, module_path=None):
    if message.get("version") != 1 or message.get("method") != "prepare":
        raise ValueError("expected a wasmbench version 1 prepare request")
    prep = message["prepare"]
    workload = prep["workload"]
    oracle = workload["oracle"]
    unsupported = ("command", "density", "checkpoint", "continuation", "guest_density", "process_snapshot")
    if prep["profile"] != "timing" or workload["abi"] != "core" or any(workload.get(key) for key in unsupported):
        raise ValueError("expected a core reactor timing workload")
    if oracle.get("float") or oracle.get("expected_trap"):
        raise ValueError("the core reactor adapter requires an integer or memory oracle")
    fields = [
        str(module_path) if module_path is not None else prep["artifact"],
        prep["artifact_sha256"],
        workload["export"],
        workload["reset"],
        workload.get("host_profile", ""),
        workload.get("initialize", ""),
        oracle["kind"],
        oracle.get("output_pointer_export", ""),
    ]
    data = bytearray(b"WGR1")
    for field in fields:
        data.extend(text(field))
    data.extend(words(workload.get("args", [])))
    data.extend(words(oracle.get("expected", [])))
    checks = oracle.get("memory", [])
    data.extend(struct.pack("<I", len(checks)))
    for check in checks:
        data.extend(struct.pack("<I", check["offset"]))
        data.extend(text(check["hex"]))
    source, vectors = workload.get("input"), workload.get("vectors")
    data.extend(struct.pack("<BB", bool(source), bool(vectors)))
    if source:
        data.extend(text(source.get("pointer_export", "")))
        data.extend(struct.pack("<I", source["offset"]))
        data.extend(text(source["hex"]))
    if vectors:
        data.extend(struct.pack("<4IQ", vectors["input_offset"], vectors["output_offset"], vectors["output_len"], vectors.get("mod", 0), workload["vector_byte_budget"]))
        data.extend(text(vectors.get("input_ptr_export", "")))
        data.extend(text(vectors.get("output_ptr_export", "")))
        data.extend(struct.pack("<I", len(vectors["cases"])))
        for case in vectors["cases"]:
            data.extend(struct.pack("<I", case["len"]))
            data.extend(text(case["out"]))
    return bytes(data)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("prepare", type=Path, help="JSON or JSONL file starting with a prepare message")
    parser.add_argument("--module-path", help="module path visible to the Linux process")
    args = parser.parse_args()
    with args.prepare.open() as source:
        request = json.loads(source.readline())
    sys.stdout.buffer.write(encode(request, args.module_path))
