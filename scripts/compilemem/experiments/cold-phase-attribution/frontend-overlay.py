# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
#
# SPDX-License-Identifier: MPL-2.0
# Copyright (c) 2026 Wago authors and contributors

import json,pathlib
root=pathlib.Path.cwd().resolve(); out=pathlib.Path('/tmp/wago-full-phase-overlay');out.mkdir(exist_ok=True)
p=root/'src/wago/source_compilation_enabled.go';s=p.read_text();s=s.replace('import (','import (\n"time"',1)
s=s.replace('railshotConfigureFrontendTable64(&features)','phaseStart := time.Now()\nvar phaseDecode,phaseValidate,phaseBackend,phasePublish time.Duration\ndefer func(){ fmt.Fprintf(os.Stderr,"WAGO_PHASES %d %d %d %d %d\\n", phaseDecode.Nanoseconds(),phaseValidate.Nanoseconds(),phaseBackend.Nanoseconds(),phasePublish.Nanoseconds(),time.Since(phaseStart).Nanoseconds()) }()\nrailshotConfigureFrontendTable64(&features)',1)
s=s.replace('m, deferredSyntax, err := decodeCompilerSource(source, decodeFeatures, decodeScratch)','phaseAt := time.Now()\nm, deferredSyntax, err := decodeCompilerSource(source, decodeFeatures, decodeScratch)\nphaseDecode = time.Since(phaseAt)',1)
s=s.replace('initialValidationErr := wasm.ValidateModuleWithAnalysis(m, validationFeatures, workers, validationLimits, &validationAnalysis)','phaseAt = time.Now()\ninitialValidationErr := wasm.ValidateModuleWithAnalysis(m, validationFeatures, workers, validationLimits, &validationAnalysis)\nphaseValidate = time.Since(phaseAt)',1)
s=s.replace('cm, err = railshotCompileValidatedModuleWith(m, compileOptions, &validationAnalysis, validationFeatures)','phaseAt = time.Now()\ncm, err = railshotCompileValidatedModuleWith(m, compileOptions, &validationAnalysis, validationFeatures)\nphaseBackend = time.Since(phaseAt)',1)
s=s.replace('published, err := publishCompilerCompiled(compiled)','phaseAt = time.Now()\npublished, err := publishCompilerCompiled(compiled)\nphasePublish = time.Since(phaseAt)',1)
q=out/'source_compilation_enabled.go';q.write_text(s);(out/'overlay.json').write_text(json.dumps({'Replace':{str(p):str(q)}}))
script=(root/'scripts/compilemem/compare-darwin.py').read_text();script=script.replace('sample = {','phase = re.search(r"WAGO_PHASES (\\d+) (\\d+) (\\d+) (\\d+) (\\d+)", result.stderr)\n                sample = {',1).replace('output.write(json.dumps(sample) + "\\n")','if phase: sample["phases_ns"] = list(map(int, phase.groups()))\n                output.write(json.dumps(sample) + "\\n")',1);(out/'compare.py').write_text(script)
