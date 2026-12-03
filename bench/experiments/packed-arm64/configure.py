# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Select the packed adapter's process environment from a core Wasm input."""
from pathlib import Path
import os

def read_u32(module, end):
    value = 0
    for shift in range(0, 35, 7):
        if module.tell() >= end:
            raise ValueError("truncated unsigned LEB")
        byte = module.read(1)
        if not byte or (shift == 28 and byte[0] > 15):
            raise ValueError("invalid unsigned LEB")
        value |= (byte[0] & 127) << shift
        if byte[0] < 128:
            return value
    raise ValueError("invalid unsigned LEB")


def inspect_module(path: Path, inspect_memory: bool):
    with path.open("rb") as module:
        size = os.fstat(module.fileno()).st_size
        if module.read(8) != b"\0asm\1\0\0\0":
            raise ValueError("expected a core WebAssembly module")
        code = data = 0
        bounded = False
        while module.tell() < size:
            section = module.read(1)[0]
            length = read_u32(module, size)
            end = module.tell() + length
            if end > size:
                raise ValueError("section extends past end of module")
            if inspect_memory and section == 2 and read_u32(module, end):
                inspect_memory = False
            elif inspect_memory and section == 5:
                count = read_u32(module, end)
                if count == 1 and read_u32(module, end) == 1:
                    initial = read_u32(module, end)
                    maximum = read_u32(module, end)
                    bounded = module.tell() == end and initial <= maximum <= 65536
            elif section == 10:
                code = length
            elif section == 11:
                data = length
            module.seek(end)
    return size, code, data, bounded


def module_shape(path: Path):
    """Return file, code section and data section sizes."""
    return inspect_module(path, False)[:3]


def process_environment(path: Path, *, bounded_memory=False):
    size, code, data, bounded = inspect_module(path, bounded_memory)
    kib = 1024
    copied = 0 < code <= 32*kib and data >= 256*kib
    if size <= 768:
        paging, plan, phases = "1", "1", "04"
    elif size <= 8*kib:
        paging, plan, phases = "1", "3", "03"
    elif size < 64*kib:
        paging, plan, phases = "2", "0", "023"
        if bounded_memory:
            # Medium modules need one purge before code emission completes.
            phases = "03" if size <= 32*kib else "23"
    elif size < 128*kib:
        paging, plan, phases = "2", "2", "012347a"
    else:
        paging, plan, phases = "0", "0", "034" if copied else "012348a"
    env = {
        "WAGO_UFFD_PLAN":paging, "WAGO_RESIDENCY_PLAN":plan,
        "GOMAXPROCS":"1", "GODEBUG":"disablethp=1", "WAGO_REACTOR_MAP_INPUT":"1",
        "WAGO_FIXTURE_RESIDENCY":phases, "WAGO_RESIDENCY_VECTOR":"1",
        "WAGO_FILE_CODE":"file" if bounded_memory and code <= 64*kib else "rolling", "WAGO_OPERAND_TAPE":"", "WAGO_SOURCE_WINDOW":"prefix",
        "WAGO_COW_ACTIVE_DATA":"cow",
        "WAGO_INITIALIZER_COPY":"park" if copied else "edges-touch" if data >= 64*kib else "edges",
        "WAGO_RECYCLE_INITIALIZER":"1","WAGO_SMALL_RESIDENCY":"1","WAGO_RELAX_INITIALIZER_SPAN":"1",
        "WAGO_CODE_READAROUND":"band16","WAGO_ARM64_REUSE_TAIL_PAGES":"1",
    }
    if bounded_memory:
        env["WAGO_BOUNDS"] = "signals" if bounded else "explicit"
    return env
