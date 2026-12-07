# Cold compilation memory

Build `go build -o compilemem ./scripts/compilemem` on Linux. In a fresh process,
run `GOMAXPROCS=1 taskset -c 0 ./compilemem path/to/module.wasm`. Pin the same
Go version, CPU, input hashes, options and build tags for both revisions. Run
alternating before/after pairs at least three times without concurrent workloads.

The command reports distinct quantities:

- `compile_peak_rss_bytes`: kernel-reported RSS high-water mark through compilation,
  including input and startup
- `startup_peak_rss_bytes`: corresponding high-water mark after loading input
- `allocated_bytes`: cumulative Go allocations during compilation
- `heap_after_compile_bytes`: current heap occupancy before a diagnostic collection
- `heap_retained_result_bytes`: live Go heap after GC while retaining compiled output
- `heap_after_close_bytes`: live Go heap after output close and GC

Retained heap includes the source input, intentionally kept reachable through
all measurements. `Compile` takes ownership of that input; the harness retains
a read-only alias so the after-close baseline still includes its bytes. Native mappings are included in RSS but not Go heap. The peak
is captured before the post-compilation diagnostic GCs. RSS has page granularity
and startup noise, so tiny modules may show no measurable peak change. Do not
subtract separate process high-water marks and label the result exact incremental
peak. Do not equate allocated bytes with peak memory, or retained heap with peak.

Compilation uses the existing public `Compile(nil, data)` path, including its
usual default explicit bounds checks, and does not run generated guest code.

Native code hashes are computed after compilation and retained-result heap
observations; hashing never contributes to reported compile RSS/allocation.
Input hashes and active data segment counts/payload/public descriptor sizes help
attribute results. The public descriptor count excludes its immutable snapshot
copy, decoder scratch, and allocator overhead; it is not whole-program memory.

For a manifest containing `id`, `path` and `sha256` entries (either an array or a
`corpus` array), use the same harness source against both pinned revisions:

```
python3 scripts/compilemem/compare.py --baseline /tmp/baseline-compilemem \
  --candidate /tmp/candidate-compilemem --manifest corpus-manifest.json \
  --output cold-memory.jsonl --repeat 5 --cpu 0
```

The runner verifies input hashes, alternates revision order, records every raw
sample immediately, and rejects mismatched native code bytes/hashes. Use it only
for ordinary deterministic corpus modules whose compilation contains no
process-specific native addresses. It launches through a lightweight shell that
forks the harness, preserves argument quoting and returns its exit status. This
avoids carrying Python's resident pre-exec RSS floor into tiny-module results.
Three calibration runs on this host matched direct shell invocation exactly:
4,636,672 startup bytes and 6,602,752 peak bytes for `tiny.wasm`; direct Python
launches instead reported an inherited 8,912,896-byte floor. Recheck this against
a direct invocation on a different host, and never subtract unrelated high-water
values to manufacture an incremental peak.

For a strict physical-RSS limit on Linux, pin the fresh process and its threads
to one CPU and collect a trace with `sched:sched_process_exec` and
`kmem:rss_stat` enabled. Start the trace before exec and stop after the process
exits. Go heap measurements and `getrusage` or
`wait4` high-water marks can miss transient resident pages.

```
python3 scripts/compilemem/rss_trace.py trace.txt --pid 117 --executable /compilemem
```

The reader verifies the trace buffer, matches the exec and replays all RSS
updates for its address space. It sums anonymous, shared-memory and file RSS.
Run latency measurements in separate, untraced processes.

## Darwin ARM64 compile-only comparison

Build the same probe source against each pinned Wago revision, using the same
Go toolchain and build settings. For example, from each checkout run
`go build -o /tmp/wago-compilemem-REV /path/to/current/scripts/compilemem/darwin/main.go`.
The probe reads one Wasm artifact and times the public compile with one function
worker. It prints elapsed nanoseconds and native-code size; it does not
instantiate or execute guest code.

On Darwin, run the paired driver under the host's benchmark lock:

```
python3 ~/benchmark-lock.py --wait --owner 'wago: cold compile comparison' -- \
  python3 scripts/compilemem/compare-darwin.py \
    --baseline /tmp/wago-compilemem-main --candidate /tmp/wago-compilemem-branch \
    --baseline-revision FULL_MAIN_COMMIT --candidate-revision FULL_BRANCH_COMMIT \
    --manifest /path/to/manifest.json --output /tmp/wago-cold.jsonl --pairs 15
```

The manifest is an array, or a `corpus` array, of records with `id`, `sha256`,
and either `artifact` or `path`; relative paths resolve against `--root`. The
driver verifies artifact hashes before launching, alternates binary order, sets
`GOMAXPROCS=1`, and records `/usr/bin/time -l` peak RSS and compile time for
each fresh process. It also records parent-observed `process_wall_ns`, which
includes launching `/usr/bin/time`, input read, configuration, output and
process exit; it is not pure compilation or startup time. Each record includes binary and manifest hashes and the
user-supplied revision label; the label is not verified against the binary.
Summarize the complete capture with:

```
python3 scripts/compilemem/summarize-darwin.py /tmp/wago-cold.jsonl \
  --manifest /path/to/manifest.json --pairs 15
```

The summary rejects a different manifest, missing workloads or paired samples,
inconsistent binaries, and varying native sizes within one variant. It reports
absolute means and medians, arithmetic and geometric means of per-workload
median ratios, the ten highest ratios, and native-size mismatches. Ratios are
candidate divided by baseline; they do not establish statistical significance.
When process-wall values are present in every sample, the summary reports them
separately; older captures without those values remain supported.
Keep build commands, Go version, machine and power state alongside the capture.
Use an independent native-byte and oracle-checked execution comparison: equal
native sizes do not imply equal bytes or runtime behavior. Peak RSS includes
startup and the input read, not only compiler scratch. The linked caller also
changes process footprint, so compare like-for-like harnesses and do not mix
these results with the Linux diagnostic above or guest/instantiation RSS.

## Fresh-process first-call summary

For a wasmbench adapter capture, request `first-call` with exactly one sample
per fresh process and alternate baseline and candidate launches. Keep the
adapter's `metadata.json` and `trial-*.json` files, including the verified
result-oracle responses. Summarize the capture against its expected cohort:

```
python3 scripts/compilemem/summarize-first-call.py /path/to/capture \
  --manifest /path/to/manifest.json --pairs 30
```

The reader checks the expected workload IDs and artifact hashes against capture
metadata, requires a complete set of paired launches, and rejects failed or
unverified adapter samples. It reports each workload's median paired log ratio,
a bootstrap interval, and arithmetic and geometric means of those workload
ratios. It uses only one measured call per process: averaging that call with
later calls on new instances can conceal process-cold behavior. An identical-
binary control and longer repeats of outliers help expose noise, particularly
for short calls; the intervals do not correct for multiple comparisons. The
reader checks recorded identities and adapter verification, but does not itself
rehash artifacts or rerun result oracles. Record and check those independently
at capture time, and do not interpret the adapter's guest RSS as compile-only
RSS.
