# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

"""Install a residency plan confined to a Linux ARM64 image's immutable LOADs."""
import json
from itertools import chain
from pathlib import Path
import struct
import sys

source, spec, out = map(Path, sys.argv[1:])
image=bytearray(source.read_bytes())
eh=struct.unpack_from("<16sHHIQQQIHHHHHH",image)
ph=struct.Struct("<IIQQQQQQ")
assert eh[0][:7]==b"\x7fELF\x02\x01\x01" and eh[1:3]==(2,183)
assert eh[9]==ph.size
segments=[ph.unpack_from(image,eh[5]+i*ph.size) for i in range(eh[10])]
readonly=[]
for kind,flags,offset,address,_,file_size,mem_size,_ in segments:
    if kind==1 and flags in (4,5):
        assert address%4096==0 and file_size==mem_size
        readonly.append((address, (address+file_size)&-4096))
assert len(readonly)==2 and readonly==sorted(readonly)

marker=struct.pack("<2Q",0xec535218aed8c0a3,0xa0976f75bde6114c)
assert image.count(marker)==1
begin=image.index(marker)+len(marker)
end=begin+4*11*96*16
assert any(typ==1 and flags==6 and off<=begin<end<=off+file_size
           for typ,flags,off,_,_,file_size,_,_ in segments)
assert not any(image[begin:end])
if spec.name=="whole-loads":
    all_plans = [[readonly for _ in range(11)]]
else:
    all_plans = json.loads(spec.read_text())
assert 1 <= len(all_plans) <= 4
assert all(len(plan) == 11 for plan in all_plans)
for stage,spans in enumerate(chain.from_iterable(all_plans)):
    assert len(spans)<=96
    assert spans==sorted(spans) and all(a[1]<=b[0] for a,b in zip(spans,spans[1:]))
    for i,(left,right) in enumerate(spans):
        assert left<right and left%4096==right%4096==0
        assert any(a<=left<right<=b for a,b in readonly)
        struct.pack_into("<2Q",image,begin+(stage*96+i)*16,left,right-left)
raw=source.read_bytes()
assert image[:begin]==raw[:begin] and image[end:]==raw[end:]
out.write_bytes(image)
out.chmod(0o755)
print("Installed plan in writable data. Immutable image ranges:",readonly)
