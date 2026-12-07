# Exact wasm.fyi MVP snapshot

This directory records the local wasm.fyi `corpora/manifest.json` generated at
2026-12-07T02:38:44.471Z, SHA-256
`8ce77137a33efb8c001bbe140d3794218fa18d9874738b6571155a933f013a44`.
It names 163 core MVP contracts and their exact result oracles and artifact
hashes. The source manifest and binaries were untracked in the local wasm.fyi
checkout at preparation time; this is a recorded local snapshot, not a claim
about any published revision. Sixty artifact hashes are absent from the
older 173-ID reconstructed set. This set must be reported separately.

`materialize.py` requires the source manifest to match the recorded bytes,
checks every artifact's path, length and hash, and writes a compile manifest
and wasmbench workload set. It retains the exact export, arguments and result
oracle. All contracts are run with a fresh instance per sample; this makes no
claim that a contract is safe for batched steady-state measurement.

```sh
python3 scripts/compilemem/experiments/wasmfyi-current/materialize.py \
  /path/to/wasm.fyi/corpora /tmp/wago-wasmfyi-current-163
python3 scripts/compilemem/experiments/wasmfyi-current/adapter-overlay.py \
  /path/to/wasmbench/adapters/wago /tmp/wago-wasmfyi-overlay
```

The adapter overlay combines the one-instance first-call measurement with the
corpus's `env.host_add` import. The callback has the same typed `i32 + i32`
implementation used by the wasm.fyi Wago adapter. The custom `identity-v1`
profile activates its import set; the additional identity import is unused by
this corpus. Build both main and candidate adapters from the same harness and
overlay, with only their Wago module replacement changed.

Run compile-only comparisons with `compare-darwin.py` and the generated
`manifest.json`. Run single-instance wall comparisons with
`experiments/batched-execution/runner.py` using `--scenario first-call
--samples 1`, followed by `verify-oracles.py` here and
`experiments/batched-execution/summarize-process-wall.py`. Process wall time
includes startup, protocol, input handling, compilation, instantiation, first
call, verification and teardown. It is distinct from compile-only time and RSS.
Use the shared host lock for builds, tests and timing captures, and preserve
power and process audits.
