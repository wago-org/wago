# ARM64 ordinary emitter opcode census

This diagnostic increments a package-global counter at each opcode visit in
`bodyLoop` and in its existing pure-integer run. It is only valid for a single
serial compile per process. It excludes shared-scalar emission and instructions
consumed internally by specialized recognizers or inline recipes; inlined body
loops and repeated function attempts are counted when they pass the ordinary
driver. Instrumentation changes the binary and is not a timing measurement.

On 173 locally reconstructed, hash-verified workloads, the diagnostic saw
421,171 visits. The largest counts were `local.get` 103,099 (24.5%), `i32.const`
65,027 (15.4%), `local.set` 23,571 (5.6%), `i32.add` 23,325 (5.5%) and
`local.tee` 21,473 (5.1%). Across workloads, the arithmetic mean of each
workload's opcode share was 22.2% local reads, 12.1% local writes/tees, 19.9%
integer constants, 23.9% integer numeric operations and 5.4% scalar memory.
Percentages of visits are not compile-time shares; different opcodes have very
different costs. The reconstructed artifacts cannot be proven identical to the
historical report's original bundle.

The raw receipt is `/tmp/wago-opcode-census-173.json` while available. To
reproduce, run `generate.py`, build a serial public compile caller with the
generated overlay, and run `census.py` with the materialized manifest, binary
and new output path. Source substitutions are asserted and the overlay writes
only under `/tmp`. Builds and census ran under the shared host lock described
in `/Users/work/LOCK.md`.
