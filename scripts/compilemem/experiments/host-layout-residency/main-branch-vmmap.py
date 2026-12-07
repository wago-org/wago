# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import hashlib,json,os,subprocess
rows=json.load(open('/tmp/wago-reconstructed-materialized/manifest.json'))
ids=['wago/tiny/add','wago/coremark/2k-performance','wago/pcre2/compile-match']
for row in rows:
 if row['id'] not in ids: continue
 path=row['artifact']
 if hashlib.sha256(open(path,'rb').read()).hexdigest()!=row['sha256']:raise RuntimeError('hash mismatch')
 for mode in ('main','normal'):
  for stage in ('floor','compiled'):
   env=dict(os.environ,GOMAXPROCS='1',WAGO_STAGE=stage)
   p=subprocess.Popen(['/tmp/wago-layout-vmmap-'+mode,path],stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True,env=env)
   if p.stdout.readline().strip()!='ready': raise RuntimeError(p.stderr.read())
   try:
    out=subprocess.run(['vmmap','-wide','-noCoalesce',str(p.pid)],text=True,capture_output=True,check=True,timeout=90)
    name=row['id'].replace('/','_')
    open(f'/tmp/wago-main-branch-vmmap-{name}-{mode}-{stage}.txt','w').write(out.stdout)
   finally:p.communicate('\n',timeout=15)
   print(row['id'],mode,stage,flush=True)
