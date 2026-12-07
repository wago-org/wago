# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5]
o=json.loads(Path('/tmp/wago-validator-loop-counts-overlay.json').read_text())
def read(rel):
 p=root/rel;return p,Path(o['Replace'][str(p)]).read_text()
def save(p,s,kind=''):
 q=Path('/tmp/wago-validator-loop-bloom-'+kind+p.name);q.write_text(s);o['Replace'][str(p)]=str(q)
p,s=read('src/core/compiler/wasm/validation_analysis.go')
s=s.replace('type experimentalLoopProof struct { function, offset uint32; writes uint64 }','type experimentalLoopProof struct { function, offset uint32; writes uint64; constants uint32 }',1)
s=s.replace('func (a *ValidatedModuleAnalysis) ExperimentalLoopProof(m *Module, function, offset int) (uint64, bool)', 'func (a *ValidatedModuleAnalysis) ExperimentalLoopProof(m *Module, function, offset int) (uint64, uint32, bool)',1)
s=s.replace('return 0, false','return 0, 0, false').replace('return p.writes,true','return p.writes,p.constants,true',1)
s+='''
// ExperimentalLoopConstBit is a conservative fingerprint. False positives
// retain the ordinary lookahead; they never permit a different lowering.
func ExperimentalLoopConstBit(value int64, typ uint8) uint32 {
 x := uint64(value) ^ uint64(typ)*0x9e3779b97f4a7c15
 x ^= x >> 33
 x *= 0xff51afd7ed558ccd
 x ^= x >> 33
 return uint32(1) << (x % 31)
}
''';save(p,s)
p,s=read('src/core/compiler/wasm/validate.go');s=s.replace(' experimentalLoopWrites uint64\n',' experimentalLoopWrites uint64\n experimentalLoopConstants uint32\n',1)
s=s.replace('experimentalLoopProof{uint32(i), counts.experimentalLoopOffset, counts.experimentalLoopWrites}', 'experimentalLoopProof{uint32(i), counts.experimentalLoopOffset, counts.experimentalLoopWrites, counts.experimentalLoopConstants}',1);save(p,s)
p,s=read('src/core/compiler/wasm/aaa_00_aaa_hot_validate.go');s=s.replace('experimentalLoopProof{uint32(i), counts.experimentalLoopOffset, counts.experimentalLoopWrites}', 'experimentalLoopProof{uint32(i), counts.experimentalLoopOffset, counts.experimentalLoopWrites, counts.experimentalLoopConstants}',1);save(p,s)
p,s=read('src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go');s=s.replace('var loopWrites uint64\n','var loopWrites uint64\n var loopConstants uint32\n',1)
s=s.replace('loopDepth, loopStart, loopWrites, loopActive = len(v.ctrls), position+2, 0, true','loopDepth, loopStart, loopWrites, loopActive, loopConstants = len(v.ctrls), position+2, 0, true, 0',1)
s=s.replace('proof.experimentalLoopWrites = loopWrites','proof.experimentalLoopWrites = loopWrites\n                proof.experimentalLoopConstants = loopConstants',1)
a='''\t\t\tif immediateEnd == 0 {
\t\t\t\tbreak run
\t\t\t}
\t\t\ttyp := I32'''
b='''\t\t\tif immediateEnd == 0 {
\t\t\t\tbreak run
\t\t\t}
            if loopActive {
                var value int64
                for i:=position+1; i<immediateEnd; i++ { value |= int64(data[i]&127) << uint(7*(i-position-1)) }
                shift := uint(7*(immediateEnd-position-1))
                if data[immediateEnd-1]&64 != 0 { value |= ^int64(0) << shift }
                typ := uint8(1)
                if opcode == 0x41 { value = int64(int32(value)) } else { typ = 2 }
                loopConstants |= ExperimentalLoopConstBit(value,typ)
                if typ == 1 && immediateEnd < len(data) && (data[immediateEnd] == 0x6e || data[immediateEnd] == 0x70) { loopConstants |= 1 << 31 }
            }
\t\t\ttyp := I32'''
assert s.count(a)==1;s=s.replace(a,b,1);save(p,s)
p,s=read('src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go')
s=s.replace('if collect == nil && f.inlineDepth == 0','if f.inlineDepth == 0',1)
a='''\t\t\t\twrites, ok := f.sc.experimentalValidation.ExperimentalLoopProof(f.m, index, r.Offset())
\t\t\t\tif ok {'''
b='''\t\t\t\twrites, constants, ok := f.sc.experimentalValidation.ExperimentalLoopProof(f.m, index, r.Offset())
                if ok && collect != nil {
                    if collect.work != nil || constants & (1 << 31) != 0 { ok = false } else {
                        for i:=0; i<int(collect.hints.loopIntConstCount); i++ {
                            typ := collect.hints.loopIntConstTypes >> (2*i) & 3
                            if typ != 3 && constants & wasm.ExperimentalLoopConstBit(collect.hints.loopIntConst[i],typ) != 0 { ok=false; break }
                        }
                    }
                }
\t\t\t\tif ok {'''
assert s.count(a)==1;s=s.replace(a,b,1);save(p,s)
Path('/tmp/wago-validator-loop-bloom-overlay.json').write_text(json.dumps(o))
a='''\t\t\t\t\treused = true
''';b='''\t\t\t\t\tvar checkUses *scopedLoopConstUses
\t\t\t\t\tif collect != nil { tmp := *collect; checkUses = &tmp }
\t\t\t\t\tcheck, calls := scanLoopSetLocals(r, f.classifier, []uint16{}, checkUses)
\t\t\t\t\tif calls || check == nil || len(check) != len(setLocals)-base || (checkUses != nil && (checkUses.mask != 0 || checkUses.blocked)) { panic("validator loop proof shape mismatch") }
\t\t\t\t\tfor i := range check { if check[i] != setLocals[base+i] { panic("validator loop proof locals mismatch") } }
\t\t\t\t\tprintln("VALIDATOR_LOOP_REUSED")
\t\t\t\t\treused = true
''';assert s.count(a)==1;s=s.replace(a,b,1);save(p,s,'debug-')
Path('/tmp/wago-validator-loop-bloom-debug-overlay.json').write_text(json.dumps(o))
