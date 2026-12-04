# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Install a qualified page plan into its matching executable layout."""
import argparse
import hashlib
import json
from pathlib import Path
import struct
import subprocess
import sys
import tempfile

here=Path(__file__).resolve().parent

def layout(path):
    image=path.read_bytes()
    eh=struct.unpack_from("<16sHHIQQQIHHHHHH",image)
    if eh[0][:7]!=b"\x7fELF\x02\x01\x01" or eh[1:3]!=(2,183):
        raise ValueError("expected a static Linux ARM64 ELF")
    sh=struct.Struct("<IIQQQQIIQQ")
    if eh[11]!=sh.size:raise ValueError("unsupported ELF section headers")
    sections=[sh.unpack_from(image,eh[6]+i*sh.size) for i in range(eh[12])]
    names=sections[eh[13]]
    strings=image[names[4]:names[4]+names[5]]
    result={}
    for idx,kind,flags,address,offset,size,*_ in sections:
        if flags&2==0:continue
        name=strings[idx:strings.index(b"\0",idx)].decode()
        # Record all allocated section ranges. Debug sections live outside
        # process memory. The Go build-info string can vary by checkout.
        entry=[address,size]
        if kind!=8 and name!=".go.buildinfo":
            entry.append(hashlib.sha256(image[offset:offset+size]).hexdigest())
        result[name]=entry
    return result

def seal(binary, plan, dest):
    expected=json.loads((plan/"layout.json").read_text())
    actual=layout(binary)
    mismatches=[k for k in sorted(actual.keys()|expected.keys()) if actual.get(k)!=expected.get(k)]
    if mismatches:raise ValueError("Page plan and executable differ in "+", ".join(mismatches))
    with tempfile.TemporaryDirectory(dir=dest.parent) as scratch:
        tmp=Path(scratch)
        subprocess.run([sys.executable,here/"install.py",binary,plan/"retire.json",tmp/"populated"],check=True)
        subprocess.run([sys.executable,here/"entry.py",tmp/"populated",tmp/"ready","--ranges",plan/"entry.json"],check=True)
        (tmp/"ready").replace(dest)

if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    for n in ("binary","plan","output"):parser.add_argument(n,type=Path)
    args=parser.parse_args()
    seal(args.binary,args.plan,args.output)
