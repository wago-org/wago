# Shared vector recipe eligibility experiment

This unqualified overlay evaluates the common policy, interruptibility,
exception, inline-local, custom-instruction, memory-width and shared-memory
conditions once at a loop rather than separately in seven vector recipes. It
keeps byte reduction and all recipe-specific conditions and call ordering.
The common fields must remain unchanged across the intervening byte-reduction
call; the memory-width lookup caches an immutable module fact.

An earlier implementation on a different branch and 148 artifacts measured
0.9965 compile and 1.0066 peak-RSS geometric ratios in 15 pairs. It was not
qualified for image or execution parity and was discarded. The user has since
set a 7 MiB mean RSS ceiling and prioritized compile and end-to-end speed, so
this new source-form probe should be evaluated on the current branch and exact
163-contract snapshot. Neither the old number nor this overlay demonstrates
that the current version is faster.

Run `python3 scripts/compilemem/experiments/vector-common-gate/generate.py` from
the repo root to write `/tmp/wago-vector-common-gate/overlay.json`. The
asserted substitutions deliberately fail if the original recipe guards or call
sequence change. The overlay must pass backend, runtime and register-check
suites, default and explicit native-image parity, option-disabled and
feature-configuration tests, TinyGo, and end-to-end measurements before it is
considered for production. Use the shared host lock for builds, tests and
measurement batches.
