# Source-order local/constant/add experiment

This is an unqualified Go overlay, not production code. For a `local.get`
followed by a one-byte `i32.const` and `i32.add`, it attempts to feed the
existing lowering routines without returning to the outer instruction loop.
It preserves source order and falls back for profiling, register checking,
select groups, streaming reduction, store forwarding, unreachable code,
pending operand rewinds, other opcodes and wider constants. If pushing the
constant triggers arena growth, it leaves the addition for the ordinary loop.

The static exact-corpus census found 2,447 short-constant occurrences across
160 of 163 artifacts; this does not count actual compiler-state eligibility or
predict performance. Neither native parity nor correctness nor a speedup is
claimed until the overlay has been tested and measured.

From the repository root, `python3 scripts/compilemem/experiments/local-const-add/generate.py`
writes source and test overlays under `/tmp`. The focused test covers positive
and negative constants, nonmatching and malformed prefixes, state fallbacks,
and arena growth. For example, with the shared host lock held:

```sh
go test -overlay /tmp/wago-local-const-add-tests-overlay.json \
  ./src/core/compiler/backend/railshot/arm64 ./src/wago
go build -overlay /tmp/wago-local-const-add-overlay.json \
  -o /tmp/wago-local-const-add-probe ./scripts/compilemem/darwin
```

If an asserted source substitution fails, inspect the current code and
rederive the semantic conditions; do not silently apply this prototype to a
changed source. A useful result must also check image bytes, metadata,
trap-visible effects, execution, feature configurations, TinyGo and scratch.
Pass `--out <directory>` to isolate generated files from other running probes.
`python3 scripts/compilemem/experiments/local-const-add/test_generate.py` checks
that the generator rejects a changed driver shape.

`generate-fixture.py /tmp/wago-local-const-add-fixture.wasm` creates 128
memory-using functions covering all one-byte signed i32 constants. Copy
`check-fixture.go.txt` to a temporary `.go` file and build it once with the
production source and once with the overlay; each must pass 512 result checks.
The memory operation keeps the functions on the ordinary backend path. Compare
native images as well; result equality alone does not prove the same lowering.

With `--giant`, the same generator creates one body containing 70,000
`local.get; i32.const; i32.add; local.set` updates. `check-giant.go.txt` checks
four modular i32 results. Measure it separately from the corpus so giant-body
arena growth, image bytes and peak RSS cannot disappear in workload averages.
