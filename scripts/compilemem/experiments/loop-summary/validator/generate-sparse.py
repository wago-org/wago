# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5];prev=json.loads(Path('/tmp/wago-validator-loop-consume-overlay.json').read_text())['Replace'];out={}
def emit(rel,s):
 p=root/rel;q=Path('/tmp/wago-validator-loop-sparse-'+p.name);q.write_text(s);out[str(p)]=str(q)
p=root/'src/core/compiler/wasm/validation_analysis.go';s=p.read_text().replace('type ValidatedModuleAnalysis struct {','type ValidatedModuleAnalysis struct {\n experimentalLoops []experimentalLoopProof',1)
s+='''
// Experimental sparse validation-to-loop summary, bounded by function index.
type experimentalLoopProof struct { function, offset uint32; writes uint64 }
const experimentalLoopFunctionLimit = 1024
func (a *ValidatedModuleAnalysis) ExperimentalLoopProof(m *Module, function, offset int) (uint64, bool) {
 if !a.ValidFor(m) || function < 0 || offset < 0 { return 0, false }
 lo, hi := 0, len(a.experimentalLoops)
 for lo < hi { mid := (lo+hi)/2; if int(a.experimentalLoops[mid].function) < function { lo = mid+1 } else { hi = mid } }
 if lo < len(a.experimentalLoops) { p:=a.experimentalLoops[lo]; if int(p.function)==function && uint64(p.offset)==uint64(offset) { return p.writes,true } }
 return 0, false
}
''';emit('src/core/compiler/wasm/validation_analysis.go',s)
p=root/'src/core/compiler/wasm/validate.go';s=p.read_text().replace('"sync"','"sync"\n "sort"\n "runtime"',1)
a='''type funcValidator struct {
''';b='''type funcValidator struct {
 experimentalCollect bool
 experimentalLoopOffset uint32
 experimentalLoopWrites uint64
''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\tdataStateCount uint32
\t}''';b='''\t\tdataStateCount uint32
        experimentalLoops []experimentalLoopProof
\t}''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tvar summary validationSegmentCounts
\t\t\tdefer func() {''';b='''\t\t\tvar summary validationSegmentCounts
            var loops []experimentalLoopProof
\t\t\tdefer func() {
                results[worker].experimentalLoops = loops''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\t\tcounts, err := v.validateFunction(&fv, &op, i, importedFuncs, widths)
\t\t\t\tif err != nil {''';b='''\t\t\t\tfv.experimentalCollect = runtime.GOARCH == "arm64" && v.analysis != nil && i < experimentalLoopFunctionLimit
\t\t\t\tcounts, err := v.validateFunction(&fv, &op, i, importedFuncs, widths)
\t\t\t\tif err != nil {''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\t\tsummary.merge(counts)
''';b='''\t\t\t\tif fv.experimentalCollect && fv.experimentalLoopOffset != 0 { loops = append(loops, experimentalLoopProof{uint32(i), fv.experimentalLoopOffset, fv.experimentalLoopWrites}) }
\t\t\t\tsummary.merge(counts)
''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\tfor i := range results {
\t\t\tv.analysis.elemStateCount''';b='''\t\tfor i := range results {
            v.analysis.experimentalLoops = append(v.analysis.experimentalLoops, results[i].experimentalLoops...)
\t\t\tv.analysis.elemStateCount''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tv.analysis.dataStateCount = max(v.analysis.dataStateCount, results[i].dataStateCount)
\t\t}
''';b='''\t\t\tv.analysis.dataStateCount = max(v.analysis.dataStateCount, results[i].dataStateCount)
\t\t}
        sort.Slice(v.analysis.experimentalLoops, func(i,j int) bool { return v.analysis.experimentalLoops[i].function < v.analysis.experimentalLoops[j].function })
''';assert s.count(a)==1;s=s.replace(a,b,1);emit('src/core/compiler/wasm/validate.go',s)
p=root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate.go';s=p.read_text();a='''\tfor i := range v.m.Code {
\t\tcounts, err := v.validateFunction(&fv, &op, i, importedFuncs, widths)''';b='''\tfor i := range v.m.Code {
        fv.experimentalCollect = runtime.GOARCH == "arm64" && v.analysis != nil && i < experimentalLoopFunctionLimit
\t\tcounts, err := v.validateFunction(&fv, &op, i, importedFuncs, widths)''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\tsummary.merge(counts)
\t}
\tif v.analysis != nil {''';b='''        if fv.experimentalCollect && fv.experimentalLoopOffset != 0 { v.analysis.experimentalLoops = append(v.analysis.experimentalLoops, experimentalLoopProof{uint32(i), fv.experimentalLoopOffset, fv.experimentalLoopWrites}) }
\t\tsummary.merge(counts)
\t}
\tif v.analysis != nil {''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''func (v *funcValidator) beginFunc(funcIndex int) {
\tv.funcIndex = funcIndex''';b='''func (v *funcValidator) beginFunc(funcIndex int) {
 v.experimentalLoopOffset, v.experimentalLoopWrites = 0, 0
\tv.funcIndex = funcIndex''';assert s.count(a)==1;s=s.replace(a,b,1);emit('src/core/compiler/wasm/aaa_00_aaa_hot_validate.go',s)
p=root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go';s=Path(prev[str(p)]).read_text()
s=s.replace('facts.ExperimentalLoopOffset == 0 && !loopActive','v.experimentalCollect && v.experimentalLoopOffset == 0 && !loopActive',1)
s=s.replace('facts.ExperimentalLoopOffset = uint32(loopStart)','if uint64(loopStart) <= uint64(^uint32(0)) { v.experimentalLoopOffset = uint32(loopStart) }',1)
s=s.replace('facts.ExperimentalLoopWrites = loopWrites','v.experimentalLoopWrites = loopWrites',1);emit('src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go',s)
# Reuse the earlier serial backend handoff but read the sparse summary.
for rel in ['src/core/compiler/backend/railshot/arm64/compile.go','src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go','src/wago/compile_source_context_arm64_disabled.go']:
 p=root/rel;out[str(p)]=prev[str(p)]
p=root/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go';s=Path(prev[str(p)]).read_text();a='''\t\t\t\tproof := f.sc.experimentalValidation.Func(index)
\t\t\t\tif proof.ExperimentalLoopOffset != 0 && int(proof.ExperimentalLoopOffset) == r.Offset() {
''';b='''\t\t\t\twrites, ok := f.sc.experimentalValidation.ExperimentalLoopProof(f.m, index, r.Offset())
\t\t\t\tif ok {
''';assert s.count(a)==1;s=s.replace(a,b,1).replace('proof.ExperimentalLoopWrites; mask != 0','writes; mask != 0',1);emit('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go',s)
Path('/tmp/wago-validator-loop-sparse-overlay.json').write_text(json.dumps({'Replace':out}))
