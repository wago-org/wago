from pathlib import Path
import json
root=Path(__file__).resolve().parents[5]
o=json.loads(Path('/tmp/wago-validator-loop-call-gate-overlay.json').read_text())
original=root/'src/core/compiler/wasm/aaa_00_aaa_hot_validate_scalar_run.go'
s=Path(o['Replace'][str(original)]).read_text()
start=s.index('func (v *funcValidator) stepScalarRunWithProof(')
end=s.index('// Every signed or unsigned LEB',start)
source='''// Experimental validator loop collector; generated into an overlay only.\npackage wasm\n\nimport "encoding/binary"\n\n'''+s[start:end]
q=Path('/tmp/wago-validator-loop-call-layout.go');q.write_text(source)
del o['Replace'][str(original)]
new=root/'src/core/compiler/wasm/zzzz_experimental_loop.go';o['Replace'][str(new)]=str(q)
Path('/tmp/wago-validator-loop-call-layout-overlay.json').write_text(json.dumps(o))
