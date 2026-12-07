# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import hashlib,json,subprocess,os,sys

if len(sys.argv) != 4:
 raise SystemExit('usage: single-loop-census.py MANIFEST PROBE OUTPUT')
rows=json.load(open(sys.argv[1]));out=[]
for w in rows:
 p=w['artifact'];assert hashlib.sha256(open(p,'rb').read()).hexdigest()==w['sha256']
 r=subprocess.run([sys.argv[2],p],capture_output=True,text=True,check=True,env=dict(os.environ,GOMAXPROCS='1'))
 funcs={};scans=[]
 for line in r.stderr.splitlines():
  f=line.split()
  if not f:continue
  if f[0]=='WAGO_FUNCTION_LOOP_WRITES':
   assert len(f)==6,line
   funcs[int(f[1])]={'loops':int(f[2]),'outside':f[3]=='true','wide':f[4]=='true','mask':int(f[5])}
  elif f[0]=='WAGO_LOOP_SCAN_WRITES':
   assert len(f)==9,line
   scans.append({'func':int(f[1]),'inline':int(f[2]),'base':int(f[3]),'mask':int(f[4]),'wide':f[5]=='true','calls':f[6]=='true','collect':f[7]=='true','constmask':int(f[8])})
 for scan in scans:
  fn=funcs.get(scan['func']);scan['proof']=bool(fn and not scan['inline'] and not scan['base'] and fn['loops']==1 and not fn['outside'] and not fn['wide'] and not scan['wide'])
  if scan['proof'] and fn['mask']!=scan['mask']:raise ValueError((w['id'],fn,scan))
 out.append({'id':w['id'],'functions':funcs,'scans':scans})
json.dump(out,open(sys.argv[3],'x'),indent=2)
print('workloads',len(out),'scans',sum(len(x['scans']) for x in out))
for label,pred in [('exact writes',lambda s:s['proof']),('exact writes call-free',lambda s:s['proof'] and not s['calls']),('exact writes call-free no constants',lambda s:s['proof'] and not s['calls'] and not s['collect']),('exact writes call-free zero constant mask',lambda s:s['proof'] and not s['calls'] and s['constmask']==0)]:
 print(label,'scans',sum(pred(s) for x in out for s in x['scans']),'workloads',sum(any(pred(s) for s in x['scans']) for x in out))
def single_loop(workload, scan):
 fn = workload['functions'].get(scan['func'])
 return bool(fn and not scan['inline'] and not scan['base'] and fn['loops'] == 1 and not fn['wide'] and not scan['wide'])
for label, pred in [('one loop',lambda w,s:single_loop(w,s)),('one loop no calls',lambda w,s:single_loop(w,s) and not s['calls']),('one loop no calls no constants',lambda w,s:single_loop(w,s) and not s['calls'] and not s['collect'])]:
 print(label,'scans',sum(pred(w,s) for w in out for s in w['scans']),'workloads',sum(any(pred(w,s) for s in w['scans']) for w in out))
print('empty write masks',sum(not s['wide'] and s['mask']==0 for w in out for s in w['scans']))
