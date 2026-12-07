# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import json,pathlib
r=pathlib.Path.cwd();o=pathlib.Path('/tmp/wago-full-phase-overlay');d=json.loads((o/'overlay-backend.json').read_text())
p=r/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go';q=o/'backend_compile.go';s=q.read_text()
s=s.replace('func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {','var experimentAttempt, experimentBody, experimentPeephole time.Duration\nvar experimentCount int\n\nfunc compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {\n experimentAttempt,experimentBody,experimentPeephole,experimentCount=0,0,0,0\n defer func(){fmt.Fprintf(os.Stderr,"WAGO_FUNCTIONS %d %d %d %d\\n",experimentAttempt.Nanoseconds(),experimentBody.Nanoseconds(),experimentPeephole.Nanoseconds(),experimentCount)}()',1)
s=s.replace('defer sc.finishCompileAttempt(m, funcIdx, &err)','phaseFunctionStart := time.Now()\n defer func(){experimentAttempt += time.Since(phaseFunctionStart);experimentCount++}()\n defer sc.finishCompileAttempt(m, funcIdx, &err)',1)
s=s.replace('func (f *fn) runBody(c *wasm.Func) error {','func (f *fn) runBody(c *wasm.Func) error {\n phaseBodyStart:=time.Now()\n defer func(){experimentBody += time.Since(phaseBodyStart)}()',1)
q2=o/'function_compile.go';q2.write_text(s);d['Replace'][str(p)]=str(q2)
p=r/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_peephole.go';s=p.read_text().replace('"encoding/binary"','"encoding/binary"\n"time"',1).replace('func (f *fn) finalizePeepholes(entryOffsets ...int) error {','func (f *fn) finalizePeepholes(entryOffsets ...int) error {\n phasePeepStart:=time.Now()\n defer func(){experimentPeephole += time.Since(phasePeepStart)}()',1);q3=o/'function_peephole.go';q3.write_text(s);d['Replace'][str(p)]=str(q3)
(o/'overlay-function.json').write_text(json.dumps(d))
s=(o/'compare-backend.py').read_text().replace('if backend: sample["backend_ns"] = list(map(int, backend.groups()))','if backend: sample["backend_ns"] = list(map(int, backend.groups()))\n                function = re.search(r"WAGO_FUNCTIONS (\\d+) (\\d+) (\\d+) (\\d+)", result.stderr)\n                if function: sample["function_ns"] = list(map(int, function.groups()))');(o/'compare-function.py').write_text(s)
