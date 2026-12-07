# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
prod=json.load(open('/tmp/wago-validator-loop-consume-overlay.json'))
scalar=str(Path(__file__).resolve().parents[5] / 'src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go')
s=Path(prod['Replace'][scalar]).read_text();s=s.replace('loopActive := false','loopActive, loopHasIntConst := false, false',1)
a='''\t\t\t\tloopDepth, loopStart, loopWrites, loopActive = len(v.ctrls), position+2, 0, true''';b='''\t\t\t\tloopDepth, loopStart, loopWrites, loopActive, loopHasIntConst = len(v.ctrls), position+2, 0, true, false''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\t\t\tfacts.ExperimentalLoopOffset = uint32(loopStart)
\t\t\t\tfacts.ExperimentalLoopWrites''';b='''\t\t\t\tfacts.ExperimentalLoopOffset = uint32(loopStart)
\t\t\t\tif loopHasIntConst { facts.ExperimentalLoopOffset |= 1 << 31 }
\t\t\t\tfacts.ExperimentalLoopWrites''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''\t\tcase opcode == 0x41 || opcode == 0x42:
\t\t\timmediateEnd''';b='''\t\tcase opcode == 0x41 || opcode == 0x42:
\t\t\tif loopActive { loopHasIntConst = true }
\t\t\timmediateEnd''';assert s.count(a)==1;s=s.replace(a,b,1)
q=Path('/tmp/wago-validator-loop-constless-scalar.go');q.write_text(s);prod['Replace'][scalar]=str(q)
control=str(Path(__file__).resolve().parents[5] / 'src/core/compiler/backend/railshot/arm64/aaa_00_aaa_hot_control.go');s=Path(prod['Replace'][control]).read_text()
a='''if collect == nil && f.inlineDepth == 0''';b='''if f.inlineDepth == 0''';assert s.count(a)==1;s=s.replace(a,b,1)
a='''if proof.ExperimentalLoopOffset != 0 && int(proof.ExperimentalLoopOffset) == r.Offset() {''';b='''if proof.ExperimentalLoopOffset != 0 && int(proof.ExperimentalLoopOffset &^ (1 << 31)) == r.Offset() && (collect == nil || (collect.work == nil && proof.ExperimentalLoopOffset & (1 << 31) == 0)) {''';assert s.count(a)==1;s=s.replace(a,b,1)
q=Path('/tmp/wago-validator-loop-constless-control.go');q.write_text(s);prod['Replace'][control]=str(q);Path('/tmp/wago-validator-loop-constless-overlay.json').write_text(json.dumps(prod))
a='''\t\t\t\t\treused = true
''';b='''\t\t\t\t\tvar checkUses *scopedLoopConstUses
\t\t\t\t\tif collect != nil { tmp := *collect; checkUses = &tmp }
\t\t\t\t\tcheck, calls := scanLoopSetLocals(r, f.classifier, []uint16{}, checkUses)
\t\t\t\t\tif calls || check == nil || len(check) != len(setLocals)-base || (checkUses != nil && (checkUses.mask != 0 || checkUses.blocked)) { panic("validator loop proof shape mismatch") }
\t\t\t\t\tfor i := range check { if check[i] != setLocals[base+i] { panic("validator loop proof locals mismatch") } }
\t\t\t\t\tprintln("VALIDATOR_LOOP_REUSED")
\t\t\t\t\treused = true
''';assert s.count(a)==1;s=s.replace(a,b,1);q=Path('/tmp/wago-validator-loop-constless-debug-control.go');q.write_text(s);prod['Replace'][control]=str(q);Path('/tmp/wago-validator-loop-constless-debug-overlay.json').write_text(json.dumps(prod))
