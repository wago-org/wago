# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5]
p=root/'src/core/compiler/wasm/validation_analysis.go';s=p.read_text();a='''type ValidatedFuncFacts struct {
\tFlags     ValidatedFuncFlags
\tBodyBytes uint32
}''';b='''type ValidatedFuncFacts struct {
\tFlags ValidatedFuncFlags
\tBodyBytes uint32
\tExperimentalLoopOffset uint32
\tExperimentalLoopWrites uint64
}''';assert s.count(a)==1;s=s.replace(a,b,1);one=Path('/tmp/wago-validator-loop-analysis.go');one.write_text(s)
p2=root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go';s=p2.read_text();a='''\tvar flags ValidatedFuncFlags
run:''';b='''\tvar flags ValidatedFuncFlags
\tloopDepth, loopStart := 0, 0
\tvar loopWrites uint64
\tloopActive := false
run:''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tposition += 2
\t\tcase opcode >= 0x02''';b='''\t\t\tif loopActive && opcode != 0x20 {
\t\t\t\tif idx >= 64 { loopActive = false } else { loopWrites |= uint64(1) << uint(idx) }
\t\t\t}
\t\t\tposition += 2
\t\tcase opcode >= 0x02''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tv.pushCtrl(kind, nil, nil) // An empty signature has no inputs to pop.
\t\t\theight = len(vals)''';b='''\t\t\tv.pushCtrl(kind, nil, nil) // An empty signature has no inputs to pop.
\t\t\tif opcode == 0x03 && facts != nil && facts.ExperimentalLoopOffset == 0 && !loopActive {
\t\t\t\tloopDepth, loopStart, loopWrites, loopActive = len(v.ctrls), position+2, 0, true
\t\t\t}
\t\t\theight = len(vals)''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\tv.restoreLocalInitialization(top.initHeight)
\t\t\tv.ctrls = v.ctrls[:len(v.ctrls)-1]''';b='''\t\t\tif loopActive && len(v.ctrls) == loopDepth {
\t\t\t\tfacts.ExperimentalLoopOffset = uint32(loopStart)
\t\t\t\tfacts.ExperimentalLoopWrites = loopWrites
\t\t\t\tloopActive = false
\t\t\t}
\t\t\tv.restoreLocalInitialization(top.initHeight)
\t\t\tv.ctrls = v.ctrls[:len(v.ctrls)-1]''';assert s.count(a)==1;s=s.replace(a,b,1)
two=Path('/tmp/wago-validator-loop-scalar.go');two.write_text(s)
p3=root/'src/wago/source_compilation_enabled.go';s=p3.read_text();a='''\trequirements := analyzeModuleRequirementsWithValidation(m, &validationAnalysis)
''';b='''\tif validationAnalysis.ValidFor(m) {
\t\tloopProofs := 0
\t\tfor i := 0; i < validationAnalysis.FuncCount(); i++ {
\t\t\tif validationAnalysis.Func(i).ExperimentalLoopOffset != 0 { loopProofs++ }
\t\t}
\t\tfmt.Fprintf(os.Stderr, "VALIDATOR_LOOP_PROOFS %d\\n", loopProofs)
\t}
\trequirements := analyzeModuleRequirementsWithValidation(m, &validationAnalysis)
''';assert s.count(a)==1;s=s.replace(a,b,1);three=Path('/tmp/wago-validator-loop-source.go');three.write_text(s)
Path('/tmp/wago-validator-loop-census-overlay.json').write_text(json.dumps({'Replace':{str(p):str(one),str(p2):str(two),str(p3):str(three)}}))
Path('/tmp/wago-validator-loop-overlay.json').write_text(json.dumps({'Replace':{str(p):str(one),str(p2):str(two)}}))
