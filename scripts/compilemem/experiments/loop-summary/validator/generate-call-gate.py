# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5]
o=json.loads(Path('/tmp/wago-validator-loop-bloom-overlay.json').read_text())
def read(rel):
 p=root/rel;return p,Path(o['Replace'][str(p)]).read_text()
def save(p,s,tag=''):
 q=Path('/tmp/wago-validator-loop-call-gate-'+tag+p.name);q.write_text(s);o['Replace'][str(p)]=str(q)
p,s=read('src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go')
a='''func (v *funcValidator) stepScalarRun(r *reader, locals []effectValue, address ValType, facts *ValidatedFuncFacts) {
 v.stepScalarRunWithProof(r, locals, address, facts, nil)
}
'''
assert s.count(a)==1;s=s.replace(a,'',1)
original=(root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go').read_text()
start=original.index('func (v *funcValidator) stepScalarRun(')
end=original.index('// Every signed or unsigned LEB',start)
insert=s.index('func (v *funcValidator) stepScalarRunWithProof(')
s=s[:insert]+original[start:end]+s[insert:];save(p,s)
p,s=read('src/core/compiler/wasm/aaa_00_aaa_hot_validate_bytebacked.go')
a='''\t\t\tif scalarLocals != nil {
\t\t\t\tv.stepScalarRunWithProof(r, scalarLocals, address, facts, segmentCounts)
\t\t\t}
'''
b='''\t\t\tif scalarLocals != nil {
                const mayCall = ValidatedFuncHasDirectCall | ValidatedFuncHasIndirectCall | ValidatedFuncHasCallRef | ValidatedFuncHasTailCall | ValidatedFuncUsesMemoryGrow | ValidatedFuncUsesGC | ValidatedFuncUsesThreads | ValidatedFuncUsesBulkMemory | ValidatedFuncUsesTableGrow | ValidatedFuncUsesExceptionHandling | ValidatedFuncMayCollect
                if segmentCounts.experimentalCollect && facts.Flags & mayCall != 0 {
                    v.stepScalarRunWithProof(r, scalarLocals, address, facts, segmentCounts)
                } else {
                    v.stepScalarRun(r, scalarLocals, address, facts)
                }
\t\t\t}
'''
assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\tif scalarLocals != nil {
\t\t\tv.stepScalarRunWithProof(r, scalarLocals, address, facts, segmentCounts)
\t\t}
''';b='''\t\tif scalarLocals != nil {
\t\t\tv.stepScalarRun(r, scalarLocals, address, facts)
\t\t}
''';assert s.count(a)==1;s=s.replace(a,b,1);save(p,s)
Path('/tmp/wago-validator-loop-call-gate-overlay.json').write_text(json.dumps(o))
p,s=read('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go')
a='''\t\t\t\t\treused = true
''';b='''\t\t\t\t\tvar checkUses *scopedLoopConstUses
\t\t\t\t\tif collect != nil { tmp := *collect; checkUses = &tmp }
\t\t\t\t\tcheck, calls := scanLoopSetLocals(r, f.classifier, []uint16{}, checkUses)
\t\t\t\t\tif calls || check == nil || len(check) != len(setLocals)-base || (checkUses != nil && (checkUses.mask != 0 || checkUses.blocked)) { panic("validator loop proof shape mismatch") }
\t\t\t\t\tfor i := range check { if check[i] != setLocals[base+i] { panic("validator loop proof locals mismatch") } }
\t\t\t\t\tprintln("VALIDATOR_LOOP_REUSED")
\t\t\t\t\treused = true
''';assert s.count(a)==1;s=s.replace(a,b,1);save(p,s,'debug-');Path('/tmp/wago-validator-loop-call-gate-debug-overlay.json').write_text(json.dumps(o))
