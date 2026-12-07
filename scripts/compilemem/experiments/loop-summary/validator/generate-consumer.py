# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5];items=json.loads(Path('/tmp/wago-validator-loop-overlay.json').read_text())['Replace']
def change(rel, data):
 p=root/rel;q=Path('/tmp/wago-validator-loop-'+p.name);q.write_text(data);items[str(p)]=str(q)
p=root/'src/core/compiler/backend/railshot/arm64/compile.go';s=p.read_text();a='''type CompileOptions struct {
''';b='''type CompileOptions struct {
\tExperimentalValidation *wasm.ValidatedModuleAnalysis
''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''type scratch struct {
''';b='''type scratch struct {
\texperimentalValidation *wasm.ValidatedModuleAnalysis
''';assert s.count(a)==1;s=s.replace(a,b,1);change('src/core/compiler/backend/railshot/arm64/compile.go',s)
p=root/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go';s=p.read_text();a='''\t\tsc.classifier = classifier
''';b='''\t\tif opts.ExperimentalValidation.ValidFor(m) { sc.experimentalValidation = opts.ExperimentalValidation }
\t\tsc.classifier = classifier
''';assert s.count(a)==1;s=s.replace(a,b,1);change('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_compile.go',s)
p=root/'src/wago/compile_source_context_arm64_disabled.go';s=p.read_text();a='''options railshotCompileOptions, _ *wasm.ValidatedModuleAnalysis, _ wasm.ValidationFeatures''';b='''options railshotCompileOptions, analysis *wasm.ValidatedModuleAnalysis, _ wasm.ValidationFeatures''';assert s.count(a)==1;s=s.replace(a,b,1);a='''\toptions.MapDeferredCode = compilerCodeStaging''';b='''\toptions.ExperimentalValidation = analysis
\toptions.MapDeferredCode = compilerCodeStaging''';assert s.count(a)==1;s=s.replace(a,b,1);change('src/wago/compile_source_context_arm64_disabled.go',s)
p=root/'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go';s=p.read_text().replace('"fmt"','"fmt"\n\t"math/bits"',1)
a='''\t\tsetLocals, hasCall := scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect)
'''
b='''\t\tvar setLocals []uint16
\t\thasCall, reused := false, false
\t\tif collect == nil && f.inlineDepth == 0 && f.localBase == 0 && len(f.customInstructions) == 0 && f.sc.experimentalValidation.ValidFor(f.m) {
\t\t\tindex := int(f.traceFuncIdx) - f.m.ImportedFuncCount()
\t\t\tif index >= 0 && index < f.sc.experimentalValidation.FuncCount() {
\t\t\t\tproof := f.sc.experimentalValidation.Func(index)
\t\t\t\tif proof.ExperimentalLoopOffset != 0 && int(proof.ExperimentalLoopOffset) == r.Offset() {
\t\t\t\t\tsetLocals = f.scratchState().loopSetLocals
\t\t\t\t\tif setLocals == nil { setLocals = []uint16{} }
\t\t\t\t\tfor mask := proof.ExperimentalLoopWrites; mask != 0; mask &= mask-1 {
\t\t\t\t\t\tsetLocals = append(setLocals, uint16(bits.TrailingZeros64(mask)))
\t\t\t\t\t}
\t\t\t\t\treused = true
\t\t\t\t}
\t\t\t}
\t\t}
\t\tif !reused { setLocals, hasCall = scanLoopSetLocals(r, f.classifier, f.scratchState().loopSetLocals, collect) }
'''
assert s.count(a)==1;s=s.replace(a,b,1);change('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go',s)
Path('/tmp/wago-validator-loop-consume-overlay.json').write_text(json.dumps({'Replace':items}))
