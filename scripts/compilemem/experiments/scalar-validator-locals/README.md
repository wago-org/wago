# Scalar validator local table

The byte-backed validator reserves a fixed 128-entry local-effect array. For
bodies of 32–127 bytes, the current path prepares at most 32 entries; for
longer bodies it prepares up to 128. This overlay prepares up to 128 entries
for every body admitted to the scalar run. Indices outside that table still
fall back to general validation, including multibyte local indices.

The Wasm validator, ARM64 backend and public runtime suites passed under the
overlay. Fifteen alternating fresh-process pairs per workload on the 173 local
reconstructed IDs, standard Go 1.27.1 on Darwin ARM64, one worker and
`GOMAXPROCS=1`, gave a candidate/control geometric compile ratio of 0.9967 and
mean peak RSS ratio of 1.0001. Native image sizes matched. Exact native bytes,
execution, other feature profiles and TinyGo were not separately qualified.
The machine was on AC with a heavily active VM and browser; this small result
does not demonstrate an improvement. The overlay was not adopted. The local
artifact hashes do not establish identity with the historical report bundle.
Raw samples and interference audit are `/tmp/wago-scalar-validator-locals-173.jsonl`
and `/tmp/wago-scalar-validator-locals-audit.txt` while available.
