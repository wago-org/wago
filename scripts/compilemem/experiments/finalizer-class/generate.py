# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
p=Path(__file__).resolve().parents[4]/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_peephole.go';s=p.read_text()
def block_end(text,pos):
 start=text.index('{',pos);depth=0
 for i in range(start,len(text)):
  if text[i]=='{':depth+=1
  elif text[i]=='}':
   depth-=1
   if depth==0:return i+1
 raise ValueError('unbalanced')
def extract(text,token):
 i=text.index(token);return text[i:block_end(text,i)]
needle='for pc := 0; pc <= len(b)-4; pc += 4 {'
pos=[];i=0
while True:
 i=s.find(needle,i)
 if i<0:break
 pos.append((i,block_end(s,i)));i=pos[-1][1]
assert len(pos)==2,pos
replacements=[]
for index,(start,end) in enumerate(pos):
 loop=s[start:end]
 assert loop.count('w := rdWord(b, pc)')==1
 def b(token):return extract(loop,token)
 store=b('if storeLoad && !storeLoadOverflow')
 address=b('if addressEligible && addressSiteN')
 addr_indirect=b('if addressEligible && isIndirectBranch')
 lineage=b('if lineageEligible {')
 indirect=b('if !compact && isIndirectBranch')
 branch=b('if t, ok := branchTarget(pc, w); ok {')
 adr=b('if validateReuse && w&0x9f000000')
 looponly={}
 if index==1:
  for key,token in [('multiply','if multiplyCompareEligible'),('neg','if condNegEligible'),('swap','if swapHeadEligible'),('reload','if scratchReloadEligible')]:looponly[key]=b(token)
 def indent(text,n):return '\n'.join('\t'*n+line.lstrip('\t') for line in text.splitlines())
 # Indentation is normalized by gofmt; the nested blocks retain their braces.
 cases={
 '0x18000000':[looponly.get('multiply',''),store,lineage],
 '0x08000000':[address],
 '0x10000000':[looponly.get('neg',''),looponly.get('swap',''),looponly.get('reload',''),lineage,adr],
 '0x14000000':[addr_indirect,indirect,branch],
 }
 t=needle+'\n\tw := rdWord(b, pc)\n\tswitch w & 0x1c000000 {\n'
 for k,blocks in cases.items():
  t+='\tcase '+k+':\n'
  for text in blocks:
   if text:t+=indent(text,2)+'\n'
 t+='\t}\n}'
 replacements.append((start,end,t))
for start,end,t in reversed(replacements):s=s[:start]+t+s[end:]
q=Path('/tmp/wago-finalizer-class.go');q.write_text(s);Path('/tmp/wago-finalizer-class-overlay.json').write_text(json.dumps({'Replace':{str(p):str(q)}}))
