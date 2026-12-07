# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5];o=json.load(open('/tmp/wago-validator-loop-sparse-overlay.json'))
def read(rel):
 p=root/rel;return p,Path(o['Replace'][str(p)]).read_text()
def save(p,s):
 q=Path('/tmp/wago-validator-loop-counts-'+p.name);q.write_text(s);o['Replace'][str(p)]=str(q)
p,s=read('src/core/compiler/wasm/validate.go')
s=s.replace(' "runtime"\n','',1)
a='''type funcValidator struct {
 experimentalCollect bool
 experimentalLoopOffset uint32
 experimentalLoopWrites uint64
''';b='''type funcValidator struct {
''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''type validationSegmentCounts struct {
\telem uint32
\tdata uint32
}''';b='''type validationSegmentCounts struct {
\telem uint32
\tdata uint32
 experimentalCollect bool
 experimentalLoopOffset uint32
 experimentalLoopWrites uint64
}''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\t\tfv.experimentalCollect = runtime.GOARCH == "arm64" && v.analysis != nil && i < experimentalLoopFunctionLimit
''';assert s.count(a)==1;s=s.replace(a,'',1)
s=s.replace('fv.experimentalCollect && fv.experimentalLoopOffset != 0 { loops = append(loops, experimentalLoopProof{uint32(i), fv.experimentalLoopOffset, fv.experimentalLoopWrites}) }','counts.experimentalCollect && counts.experimentalLoopOffset != 0 { loops = append(loops, experimentalLoopProof{uint32(i), counts.experimentalLoopOffset, counts.experimentalLoopWrites}) }',1);save(p,s)
p,s=read('src/core/compiler/wasm/aaa_00_aaa_hot_validate.go')
a='''        fv.experimentalCollect = runtime.GOARCH == "arm64" && v.analysis != nil && i < experimentalLoopFunctionLimit
''';assert s.count(a)==1;s=s.replace(a,'',1)
s=s.replace('fv.experimentalCollect && fv.experimentalLoopOffset != 0 { v.analysis.experimentalLoops = append(v.analysis.experimentalLoops, experimentalLoopProof{uint32(i), fv.experimentalLoopOffset, fv.experimentalLoopWrites}) }','counts.experimentalCollect && counts.experimentalLoopOffset != 0 { v.analysis.experimentalLoops = append(v.analysis.experimentalLoops, experimentalLoopProof{uint32(i), counts.experimentalLoopOffset, counts.experimentalLoopWrites}) }',1)
a=''' v.experimentalLoopOffset, v.experimentalLoopWrites = 0, 0
''';assert s.count(a)==1;s=s.replace(a,'',1)
a='''\tfn := &v.m.Code[localIndex]
''';b='''\tcounts.experimentalCollect = runtime.GOARCH == "arm64" && v.analysis != nil && localIndex < experimentalLoopFunctionLimit
\tfn := &v.m.Code[localIndex]
''';assert s.count(a)==1;s=s.replace(a,b,1);save(p,s)
p,s=read('src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go')
a='''func (v *funcValidator) stepScalarRun(r *reader, locals []effectValue, address ValType, facts *ValidatedFuncFacts) {''';b='''func (v *funcValidator) stepScalarRun(r *reader, locals []effectValue, address ValType, facts *ValidatedFuncFacts) {
 v.stepScalarRunWithProof(r, locals, address, facts, nil)
}
func (v *funcValidator) stepScalarRunWithProof(r *reader, locals []effectValue, address ValType, facts *ValidatedFuncFacts, proof *validationSegmentCounts) {''';assert s.count(a)==1;s=s.replace(a,b,1)
s=s.replace('facts != nil && v.experimentalCollect && v.experimentalLoopOffset == 0','facts != nil && proof != nil && proof.experimentalCollect && proof.experimentalLoopOffset == 0',1).replace('v.experimentalLoopOffset = uint32(loopStart)','proof.experimentalLoopOffset = uint32(loopStart)',1).replace('v.experimentalLoopWrites = loopWrites','proof.experimentalLoopWrites = loopWrites',1);save(p,s)
p=root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate_bytebacked.go';s=p.read_text();a='''v.stepScalarRun(r, scalarLocals, address, facts)''';assert s.count(a)==2;s=s.replace(a,'''v.stepScalarRunWithProof(r, scalarLocals, address, facts, segmentCounts)''');save(p,s)
Path('/tmp/wago-validator-loop-counts-overlay.json').write_text(json.dumps(o))
