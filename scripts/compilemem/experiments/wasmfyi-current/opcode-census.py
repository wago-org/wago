#!/usr/bin/env python3
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Count static MVP instruction sequences; this is not validation or timing."""
import argparse
import collections
import hashlib
import json
import pathlib

parser = argparse.ArgumentParser()
parser.add_argument("manifest", type=pathlib.Path)
args = parser.parse_args()
manifest = json.loads(args.manifest.read_text())
opcodes = collections.Counter()
pairs = collections.Counter()
triples = collections.Counter()
functions = 0
short_local_const_add = 0
short_local_const_add_by_workload = collections.Counter()
loop_memory_functions = 0
loops_in_memory_functions = 0


def skip_leb(data, offset):
    while True:
        byte = data[offset]
        offset += 1
        if byte < 128:
            return offset


def unsigned_leb(data, offset):
    end = skip_leb(data, offset)
    value = sum((byte & 127) << (7 * index) for index, byte in enumerate(data[offset:end]))
    return value, end


def scan_code(data, offset, section_end, ident):
    global functions, short_local_const_add, loop_memory_functions, loops_in_memory_functions
    count, offset = unsigned_leb(data, offset)
    for _ in range(count):
        size, offset = unsigned_leb(data, offset)
        end = offset + size
        locals_count, offset = unsigned_leb(data, offset)
        for _ in range(locals_count):
            _, offset = unsigned_leb(data, offset)
            offset += 1  # value type
        depth = 1
        frames = [0]
        loop_count = 0
        loop_memory = False
        prior = []
        previous_short_const = False
        functions += 1
        while offset < end:
            op = data[offset]
            offset += 1
            opcodes[op] += 1
            if 0x28 <= op <= 0x40 and 0x03 in frames:
                loop_memory = True
            if op == 0x6a and prior == [0x20, 0x41] and previous_short_const:
                short_local_const_add += 1
                short_local_const_add_by_workload[ident] += 1
            short_const = False
            if prior:
                pairs[(prior[-1], op)] += 1
            if len(prior) > 1:
                triples[(prior[-2], prior[-1], op)] += 1
            prior = (prior + [op])[-2:]
            if op in (0x02, 0x03, 0x04):
                depth += 1
                frames.append(op)
                if op == 0x03:
                    loop_count += 1
                offset = skip_leb(data, offset)  # block type
            elif op == 0x0b:
                depth -= 1
                frames.pop()
                if depth == 0:
                    break
            elif op in (0x0c, 0x0d, 0x10, 0x20, 0x21, 0x22, 0x23, 0x24, 0x3f, 0x40, 0x41, 0x42):
                start = offset
                offset = skip_leb(data, offset)
                short_const = op == 0x41 and offset == start + 1
            elif op == 0x0e:
                labels, offset = unsigned_leb(data, offset)
                for _ in range(labels + 1):
                    offset = skip_leb(data, offset)
            elif op == 0x11 or 0x28 <= op <= 0x3e:
                offset = skip_leb(data, offset)
                offset = skip_leb(data, offset)
            elif op == 0x43:
                offset += 4
            elif op == 0x44:
                offset += 8
            elif op in (0x00, 0x01, 0x05, 0x0f, 0x1a, 0x1b) or 0x45 <= op <= 0xbf:
                pass
            else:
                raise ValueError(f"{ident}: unsupported opcode {op:#x}")
            previous_short_const = short_const
        if depth != 0 or offset != end:
            raise ValueError(f"{ident}: incomplete or malformed function")
        if loop_memory:
            loop_memory_functions += 1
            loops_in_memory_functions += loop_count
    if offset != section_end:
        raise ValueError(f"{ident}: code section length mismatch")


for workload in manifest:
    data = pathlib.Path(workload["artifact"]).read_bytes()
    if hashlib.sha256(data).hexdigest() != workload["sha256"]:
        raise ValueError(f"{workload['id']}: artifact hash mismatch")
    if data[:8] != b"\0asm\1\0\0\0":
        raise ValueError(f"{workload['id']}: invalid Wasm header")
    offset = 8
    while offset < len(data):
        section = data[offset]
        offset += 1
        size, offset = unsigned_leb(data, offset)
        end = offset + size
        if end > len(data):
            raise ValueError(f"{workload['id']}: section extends beyond artifact")
        if section == 10:
            scan_code(data, offset, end, workload["id"])
        offset = end

print("modules", len(manifest), "functions", functions, "instructions", sum(opcodes.values()))
print("local.get / one-byte i32.const / i32.add", short_local_const_add)
print("workloads containing that sequence", len(short_local_const_add_by_workload))
print("functions with loop memory", loop_memory_functions, "loops in those functions", loops_in_memory_functions)
print("highest counts", short_local_const_add_by_workload.most_common(10))
for label, counter in (("opcodes", opcodes), ("pairs", pairs), ("triples", triples)):
    entries = []
    for key, count in counter.most_common(15):
        text = " ".join(f"{op:02x}" for op in key) if isinstance(key, tuple) else f"{key:02x}"
        entries.append((text, count))
    print(label, entries)
