"""Select the packed adapter's process environment from a core Wasm input."""
from pathlib import Path
import os

def module_shape(path: Path):
    """Read section headers only. Section sizes exclude the ID and length."""
    with path.open("rb") as module:
        size = os.fstat(module.fileno()).st_size
        if module.read(8) != b"\0asm\1\0\0\0":
            raise ValueError("expected a core WebAssembly module")
        code = data = 0
        while module.tell() < size:
            section = module.read(1)[0]
            length = 0
            for shift in range(0, 35, 7):
                byte = module.read(1)
                if not byte or (shift == 28 and byte[0] > 15):
                    raise ValueError("invalid section length")
                length |= (byte[0] & 127) << shift
                if byte[0] < 128:
                    break
            if length > size - module.tell():
                raise ValueError("section extends past end of module")
            if section == 10:
                code = length
            elif section == 11:
                data = length
            module.seek(length, os.SEEK_CUR)
    return size, code, data

def process_environment(path: Path):
    size, code, data = module_shape(path)
    kib = 1024
    copied = 0 < code <= 32*kib and data >= 256*kib
    if size <= 768:
        paging, plan, phases = "1", "1", "04"
    elif size <= 8*kib:
        paging, plan, phases = "1", "3", "03"
    elif size < 64*kib:
        paging, plan, phases = "2", "0", "023"
    elif size < 128*kib:
        paging, plan, phases = "2", "2", "012347a"
    else:
        paging, plan, phases = "0", "0", "034" if copied else "012348a"
    return {
        "WAGO_UFFD_PLAN":paging, "WAGO_RESIDENCY_PLAN":plan,
        "GOMAXPROCS":"1", "GODEBUG":"disablethp=1", "WAGO_REACTOR_MAP_INPUT":"1",
        "WAGO_FIXTURE_RESIDENCY":phases, "WAGO_RESIDENCY_VECTOR":"1",
        "WAGO_FILE_CODE":"rolling", "WAGO_OPERAND_TAPE":"", "WAGO_SOURCE_WINDOW":"prefix",
        "WAGO_COW_ACTIVE_DATA":"cow",
        "WAGO_INITIALIZER_COPY":"park" if copied else "edges-touch" if data >= 64*kib else "edges",
        "WAGO_RECYCLE_INITIALIZER":"1","WAGO_SMALL_RESIDENCY":"1","WAGO_RELAX_INITIALIZER_SPAN":"1",
        "WAGO_CODE_READAROUND":"band16","WAGO_ARM64_REUSE_TAIL_PAGES":"1",
    }
