# ARM64 loop source effects

The ARM64 backend's existing loop lookahead now accumulates a conservative
union of Wasm source effects while it collects local-write and loop-recipe
facts. It uses the shared scalar opcode descriptors and, after decoding a
prefix, the shared prefixed-opcode descriptors. This is a bounded loop summary,
not a second instruction IR or a replacement for validation.

The summary becomes usable only after the matching loop end is decoded. A
truncated instruction, invalid immediate, exhausted work budget, or absent
lookahead leaves it incomplete, and every effect query then answers
conservatively. Nested instructions contribute to the enclosing loop; bytes
inside immediates are never treated as instructions. Calls and unclassified
instructions include all possible effects. GC instructions currently remain
unknown rather than relying on incomplete subopcode knowledge.

The first consumer is the GC array-copy loop recognizer: it is skipped only
when a complete summary proves that the loop has no GC effect. The recognizer
still checks its entire pattern, and an incomplete summary uses the existing
path. No instruction is reordered. Source memory effects, possible traps, native
register clobbers and safepoints remain distinct; proving a bound does not
erase a memory dependency.

The shared effects, ARM64 backend and public runtime suites passed, including
the retained GC array-copy execution and trap cases. Register-check and focused
no-GC and no-SIMD configurations passed. The local 163-contract snapshot gave
326 matching native images in default and explicit bounds modes. A 30-pair
compile-only guardrail on Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`,
measured a 1.0089 candidate/current geometric compile ratio and 1.0015 RSS
ratio. The host was not isolated; these measurements do not prove a precise
cost or establish execution timing parity. Raw capture and summary are
`/tmp/wago-loop-effects-163.jsonl` and
`/tmp/wago-loop-effects-163-summary.json` while available.

This integration does not yet provide per-instruction effects to scheduling,
function summaries to callers, function-wide register planning, or a
validator-to-backend handoff. Those remain separate work; none can infer safe
motion solely from this union.
