# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import os,subprocess
artifact='/tmp/wago-reconstructed-materialized/artifacts/b1db87bef75ea124f339b6331951ae1406581add804b44f6b6ccf696d0c3674a.wasm'
for mode in ('normal','random'):
 for stage in ('floor','compiled'):
  env=dict(os.environ,GOMAXPROCS='1',WAGO_STAGE=stage)
  p=subprocess.Popen(['/tmp/wago-layout-vmmap-'+mode,artifact],stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True,env=env)
  if p.stdout.readline().strip()!='ready': raise RuntimeError(p.stderr.read())
  try:
   out=subprocess.run(['vmmap','-wide','-noCoalesce',str(p.pid)],text=True,capture_output=True,check=True,timeout=90)
   open('/tmp/wago-layout-vmmap-'+mode+'-'+stage+'.txt','w').write(out.stdout)
  finally:
   p.communicate('\n',timeout=15)
  print(mode,stage,'done',flush=True)
