# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Install file VMA boundaries before the original static Linux entry point."""
from pathlib import Path
from struct import pack_into
import argparse
import hashlib
import json
import struct
import shutil
import subprocess
import tempfile

PAGE = 4096
ELF = struct.Struct("<16sHHIQQQIHHHHHH")
PROGRAM = struct.Struct("<IIQQQQQQ")

def llvm(name):
    tool = shutil.which(name)
    if not tool:
        raise SystemExit(f"Place {name} on PATH to assemble the Linux entry point.")
    return tool

def address_after(value):
    return (value+PAGE-1)&-PAGE


def entry_blob(ranges, at, original_entry):
    # UFFD_USER_MODE_ONLY | O_CLOEXEC, API + asynchronous WP registration.
    # No ioctl applies write protection and no event thread is needed.
    asm = """
.text
stp x0, x1, [sp, #-16]!
stp x2, x8, [sp, #-16]!
stp x9, x10, [sp, #-16]!
stp x11, x12, [sp, #-16]!
sub sp, sp, #32
movz x0, #1
movk x0, #8, lsl #16
mov x8, #282
svc #0
tbnz x0, #63, failed
mov x12, x0
mov x9, #0xaa
mov x10, #0x8000
stp x9, x10, [sp]
str xzr, [sp, #16]
movz x1, #0xaa3f
movk x1, #0xc018, lsl #16
mov x2, sp
mov x8, #29
svc #0
tbnz x0, #63, failed
// Use the full registration plan when the variable is absent or malformed.
add x0, sp, #96
ldr x1, [x0]
add x0, x0, #16
add x11, x0, x1, lsl #3
mov w1, #0
next_env:
ldr x0, [x11], #8
cbz x0, select_plan
adr x9, plan_name
name_byte:
ldrb w2, [x9], #1
cbz w2, read_index
ldrb w10, [x0], #1
cmp w2, w10
b.ne next_env
b name_byte
read_index:
ldrb w2, [x0]
sub w2, w2, #48
cmp w2, #3
b.hi select_plan
ldrb w10, [x0, #1]
cbnz w10, select_plan
mov w1, w2
select_plan:
adr x9, plans
ldr w0, [x9, x1, lsl #2]
add x9, x9, x0
ldr x11, [x9], #8
loop:
ldp x0, x1, [x9], #16
stp x0, x1, [sp]
mov x10, #2
stp x10, xzr, [sp, #16]
mov x0, x12
movz x1, #0xaa00
movk x1, #0xc020, lsl #16
mov x2, sp
mov x8, #29
svc #0
tbnz x0, #63, failed
subs x11, x11, #1
b.ne loop
add sp, sp, #32
ldp x11, x12, [sp], #16
ldp x9, x10, [sp], #16
ldp x2, x8, [sp], #16
ldp x0, x1, [sp], #16
.inst 0x0badc0de
failed:
neg x0, x0
add x0, x0, #64
mov x8, #93
svc #0
brk #0
.p2align 3
plans:
.long plan0 - plans, plan1 - plans, plan2 - plans, plan3 - plans
{tables}
plan_name:
.asciz "WAGO_UFFD_PLAN="
"""
    tables = []
    for i, spans in enumerate(ranges):
        tables.extend([f"plan{i}:", f".quad {len(spans)}"])
        tables.extend(f".quad {a}, {b-a}" for a,b in spans)
    asm = asm.format(tables=chr(10).join(tables))
    with tempfile.TemporaryDirectory(prefix='wago-uffd-entry-') as folder:
        obj=Path(folder)/'entry.o'
        binary=Path(folder)/'entry.bin'
        subprocess.run([llvm('llvm-mc'),'-triple=aarch64-linux-gnu','--filetype=obj','-o',obj],input=asm,text=True,check=True)
        subprocess.run([llvm('llvm-objcopy'),'-O','binary','--only-section=.text',obj,binary],check=True)
        raw=bytearray(binary.read_bytes())
    marker=(0x0badc0de).to_bytes(4,'little')
    assert raw.count(marker)==1
    offset=raw.index(marker)
    distance=original_entry-(at+offset)
    assert distance%4==0 and -(1<<27)<=distance<(1<<27)
    pack_into('<I',raw,offset,0x14000000|((distance//4)&0x3ffffff))
    return raw

def main():
    p=argparse.ArgumentParser()
    p.add_argument('binary',type=Path)
    p.add_argument('out',type=Path)
    policy = p.add_mutually_exclusive_group(required=True)
    policy.add_argument('--ranges', type=Path)
    policy.add_argument('--read-only', action='store_true')
    args=p.parse_args()
    original=args.binary.read_bytes()
    fields=list(ELF.unpack_from(original))
    magic,kind,arch,_,entry,phoff,_,_,ehsize,phsize,phnum,*_=fields
    assert magic.startswith(b'\x7fELF\x02\x01') and (kind,arch,ehsize,phsize)==(2,183,ELF.size,PROGRAM.size)
    assert phoff==64 and phnum==6
    headers=[PROGRAM.unpack_from(original,phoff+i*phsize) for i in range(phnum)]
    loads=[h for h in headers if h[0]==1]
    immutable=[h for h in loads if h[1] in (4,5)]
    assert len(immutable)==2 and len(loads)==3 and not any(h[0]==3 for h in headers)
    assert loads==sorted(loads,key=lambda h:h[3])
    if args.read_only:
        readonly, = (h for h in immutable if h[1] == 4)
        ranges = [[[readonly[3], address_after(readonly[3] + readonly[6])]]] * 4
    else:
        ranges = json.loads(args.ranges.read_text())
    assert len(ranges)==4
    for spans in ranges:
        assert spans and all(0<=a<b and a%PAGE==b%PAGE==0 for a,b in spans)
        assert spans==sorted(spans) and all(left[1]<=right[0] for left,right in zip(spans,spans[1:]))
        assert all(any(h[3]<=a<b<=address_after(h[3]+h[6]) for h in immutable) for a,b in spans)
    gap,address=max((n[3]-address_after(h[3]+h[6]),address_after(h[3]+h[6])) for h,n in zip(loads,loads[1:]))
    entry_code=entry_blob(ranges,address,entry)
    assert address_after(len(entry_code))<=gap
    binary=bytearray(original)
    offset=address_after(len(original)); binary.extend(bytes(offset-len(binary))); binary.extend(entry_code)
    insertion=next(i for i,h in enumerate(headers) if h[0]==1 and h[3]>address)
    headers.insert(insertion,(1,5,offset,address,address,len(entry_code),len(entry_code),PAGE))
    end=phoff+len(headers)*phsize
    shoff, shsize, shnum=fields[6],fields[11],fields[12]
    old_end=phoff+phnum*phsize
    if shoff < end:
        note_offset, = (h[2] for h in headers if h[0]==4)
        assert old_end<=shoff<end<note_offset and shoff+shsize*shnum<=note_offset
        assert not any(original[old_end:shoff])
        new_shoff=(len(binary)+7)&~7
        binary.extend(bytes(new_shoff-len(binary)))
        binary.extend(original[shoff:shoff+shsize*shnum])
        fields[6]=new_shoff
    else:
        assert not any(original[old_end:end])
    for i,h in enumerate(headers):
        if h[0]==6:
            kind,flags,off,va,pa,_,_,align=h
            h=(kind,flags,off,va,pa,len(headers)*phsize,len(headers)*phsize,align)
        PROGRAM.pack_into(binary,phoff+i*phsize,*h)
    fields[4]=address
    fields[10]=len(headers)
    ELF.pack_into(binary,0,*fields)
    assert binary[end:len(original)]==original[end:]
    args.out.write_bytes(binary);args.out.chmod(0o755)
    print(len(ranges),'immutable registrations;',len(entry_code),'extra mapped bytes;',len(binary)-len(original),'disk bytes')
    print('original/partitioned SHA-256',hashlib.sha256(original).hexdigest(),hashlib.sha256(binary).hexdigest())

if __name__=='__main__':
    main()
