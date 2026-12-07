# Operand stride diagnostic

This unqualified overlay pads the ARM64 pointer-free operand record from 24 to
32 bytes. The hypothesis is that a power-of-two stride may make repeated stable
ID-to-address conversions cheaper. It increases node backing capacity by one
third and may worsen cache behavior or RSS. It is a diagnostic rather than a
claim that a larger arena meets the architecture or performance targets.

From the repo root, run `python3 scripts/compilemem/experiments/padded-operand/generate.py`
to write source and test overlays under `/tmp`. The test overlay adjusts only
the expected node size; all existing backend and runtime checks still apply.
Use the shared host lock for test/build and for separate timing captures. Any
candidate must be checked for full scratch capacity, fresh-process peak RSS,
image bytes, correctness, execution, feature profiles and TinyGo.
