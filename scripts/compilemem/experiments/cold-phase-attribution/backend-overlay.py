# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import json,pathlib
r=pathlib.Path.cwd().resolve();o=pathlib.Path('/tmp/wago-full-phase-overlay');d=json.loads((o/'overlay.json').read_text())
p=r/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go';s=p.read_text()
s=s.replace('func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {','func compileModuleWith(m *wasm.Module, opts CompileOptions) (*a64.CompiledModule, error) {\n phaseTotal := time.Now()\n var phaseHint, phaseLoop time.Duration\n defer func(){fmt.Fprintf(os.Stderr,"WAGO_BACKEND %d %d %d\\n",phaseHint.Nanoseconds(),phaseLoop.Nanoseconds(),time.Since(phaseTotal).Nanoseconds())}()',1)
s=s.replace('allHints, hintSidecar, globalScores, err := computeModuleHintsWithGrowCalls(', 'phaseHintStart := time.Now()\n\tallHints, hintSidecar, globalScores, err := computeModuleHintsWithGrowCalls(',1)
needle='\n\tif err != nil {';pos=s.index(needle,s.index('phaseHintStart := time.Now()'));s=s[:pos]+'\n\tphaseHint = time.Since(phaseHintStart)'+s[pos:]
s=s.replace('\t\tfor i := range m.Code {\n\t\t\tvar st *CodegenStats','\t\tphaseLoopStart := time.Now()\n\t\tfor i := range m.Code {\n\t\t\tvar st *CodegenStats',1)
s=s.replace('\t\tms.setNodeScratchStats(sc)','\t\tphaseLoop = time.Since(phaseLoopStart)\n\t\tms.setNodeScratchStats(sc)',1)
q=o/'backend_compile.go';q.write_text(s);d['Replace'][str(p)]=str(q);(o/'overlay-backend.json').write_text(json.dumps(d))
s=(o/'compare.py').read_text().replace('if phase: sample["phases_ns"] = list(map(int, phase.groups()))','if phase: sample["phases_ns"] = list(map(int, phase.groups()))\n                backend = re.search(r"WAGO_BACKEND (\\d+) (\\d+) (\\d+)", result.stderr)\n                if backend: sample["backend_ns"] = list(map(int, backend.groups()))')
(o/'compare-backend.py').write_text(s)
