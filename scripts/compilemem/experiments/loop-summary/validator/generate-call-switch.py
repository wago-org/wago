# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

from pathlib import Path
import json
root=Path(__file__).resolve().parents[5]
o=json.loads(Path('/tmp/wago-validator-loop-call-gate-overlay.json').read_text())
p=root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate_bytebacked.go'
s=Path(o['Replace'][str(p)]).read_text().replace('"runtime"','"runtime"\n "os"',1)
s=s.replace('func (dm *directModule) populateCodeBodies()', 'var ExperimentalLoopGateEnabled = os.Getenv("WAGO_EXPERIMENT_VALIDATOR_LOOP") == "1"\n\nfunc (dm *directModule) populateCodeBodies()',1)
s=s.replace('if segmentCounts.experimentalCollect && facts.Flags & mayCall != 0 {','if ExperimentalLoopGateEnabled && segmentCounts.experimentalCollect && facts.Flags & mayCall != 0 {',1)
q=Path('/tmp/wago-validator-loop-call-switch-byte.go');q.write_text(s);o['Replace'][str(p)]=str(q)
p=root/'src/wago/compile_source_context_arm64_disabled.go';s=Path(o['Replace'][str(p)]).read_text().replace('options.ExperimentalValidation = analysis','if wasm.ExperimentalLoopGateEnabled { options.ExperimentalValidation = analysis }',1)
q=Path('/tmp/wago-validator-loop-call-switch-context.go');q.write_text(s);o['Replace'][str(p)]=str(q)
Path('/tmp/wago-validator-loop-call-switch-overlay.json').write_text(json.dumps(o))
s=(root/'scripts/compilemem/compare-darwin.py').read_text().replace('env=env, check=True, capture_output=True, text=True,','env=dict(env, WAGO_EXPERIMENT_VALIDATOR_LOOP="1" if variant == "candidate" else "0"), check=True, capture_output=True, text=True,',1)
Path('/tmp/wago-validator-loop-call-switch-compare.py').write_text(s)
