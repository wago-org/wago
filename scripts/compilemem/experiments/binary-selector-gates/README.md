# Binary selector opcode gates

The overlay checks the opcode prerequisites of three existing tree selectors
before calling them: linear integer trees admit add/sub, inverted logical
operations admit and/or/xor, and shifted-register ALU admits those five
operations. Existing selector order and successful lowering are unchanged.

ARM64 backend and public runtime suites passed. In 15 alternating fresh-process
pairs per workload across 173 locally reconstructed IDs, standard Go 1.27.1
on Darwin ARM64, one worker and `GOMAXPROCS=1`, the candidate/control geometric
compile ratio was 0.9987 and mean peak RSS ratio 1.0002. Native image sizes
matched. Exact bytes, metadata, execution and other feature profiles were not
qualified; host activity and binary layout can affect this small signal. The
local hashes do not establish identity with the historical report bundle.
The overlay was not adopted. Raw samples and host audit are
`/tmp/wago-binary-selector-gates-173.jsonl` and
`/tmp/wago-binary-selector-gates-audit.txt` while available. The shared host
lock covered builds, tests and capture.
