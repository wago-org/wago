# Cold compile phase attribution

This diagnostic uses temporary Go overlays and an identical compile-only caller
to locate costs; it does not change the production compiler. From the repository
root, generate both overlays with:

```sh
python3 scripts/compilemem/experiments/cold-phase-attribution/frontend-overlay.py
python3 scripts/compilemem/experiments/cold-phase-attribution/backend-overlay.py
cp scripts/compilemem/experiments/cold-phase-attribution/caller.go.txt /tmp/wago-cold-phase-caller.go
go build -overlay /tmp/wago-full-phase-overlay/overlay-backend.json \
  -o /tmp/wago-full-phase-overlay/backend-probe /tmp/wago-cold-phase-caller.go
```

The generated `compare.py` and `compare-backend.py` accept the same options as
`scripts/compilemem/compare-darwin.py`. The former instruments frontend stages;
the latter instruments both frontend and backend. Use a baseline built from the
same caller and source without an overlay. Verify input hashes and coordinate
builds and measurements through the host's shared lock. Overlays target source
text and must be inspected if source changes; failure to apply is not an excuse
to silently omit a timing boundary.

On Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, 15 fresh-process
pairs for each of the 173 reconstructed local workload IDs gave mean ratios
of workload-median phase times to their uninstrumented workload-median compile
times as follows:

| Phase | Frontend overlay | Backend overlay |
| --- | ---: | ---: |
| Decode | 4.05% | — |
| Validation | 7.12% | — |
| Complete backend | 72.19% | 72.12% |
| Backend hint collection | — | 6.56% |
| Backend function loop | — | 60.74% |
| Backend remainder | — | 4.82% |
| Publication call | 1.67% | — |

The function loop includes code-buffer operations and finalization, not just
instruction selection. Backend remainder includes setup and module fixups.
These are ratios of separately measured medians, not additive phase shares or
strict speedup ceilings. Timing calls, stderr output and binary-layout changes
perturb the result: the frontend and backend overlays respectively measured
1.0117 and 1.0343 times the uninstrumented compile geometric mean. The host
was not isolated from unrelated activity. The reconstructed artifacts have
verified hashes but cannot be proven identical to the historical report's
artifacts. Raw samples and summaries: `/tmp/wago-full-phase-173.jsonl`,
`/tmp/wago-full-phase-173-summary.json`, `/tmp/wago-backend-phase-173.jsonl`
and `/tmp/wago-backend-phase-173-summary.json`.

For a finer but more intrusive function-level diagnostic, run
`function-overlay.py` after the two generators above, then build with
`/tmp/wago-full-phase-overlay/overlay-function.json` and use the generated
`compare-function.py`. This diagnostic uses package-global counters and is
only valid for a single compile with one function worker per process; it is
not suitable for concurrent compilation. On the same 173 local IDs and 15
fresh-process pairs, the arithmetic means of workload-median function-attempt,
body-lowering and peephole times divided by uninstrumented compile time were
60.88%, 45.71% and 5.61%. The difference between the first and the latter two
was 9.56%, including setup and other finalization. There were six function
attempts per workload on average, with median one. These independently timed
subphases are not additive exact shares, and the per-function timer overhead
increased the instrumented compile geometric mean by 5.31%. Raw samples and
summary: `/tmp/wago-function-phase-173.jsonl` and
`/tmp/wago-function-phase-173-summary.json`.

## Darwin weighted CPU profile

`weighted-plan.py` derives inverse-cold-time iteration weights from a paired
capture, verifies each artifact's hash, and writes a tab-separated plan.
`weighted-profile.go.txt` compiles the plan repeatedly with one Go worker;
copy it to a `.go` path before building. Use the shared host lock for build
and capture. The default 40 rounds are repeated warm compiles, so this profile
must not be interpreted as fresh-process latency or RSS.

A 173-ID Darwin ARM64 capture on this branch sampled 21.56 seconds over 24.45
seconds. The largest reported stacks were `runtime.kevent` under Go GC
world-restart (31.2%), `syscall.rawsyscalln` (16.4%), `runtime.madvise`
(12.8%) and native word stores attributed to `encoding/binary.PutUint32`
(11.0%). These samples include runtime and operating-system activity; on this
host `kevent` stacks can include time spent in the runtime poller, while
stores to mapped output can include page faults. They are not a cold-path
cost breakdown and cannot be treated as independent CPU savings. A virtual
machine, browser and other activity were present. The corresponding earlier
Linux warm profile had a substantially different distribution, making the
separate Darwin capture useful as a caution against directly transferring its
hotspot shares. Raw profile, plan, top and host audit are
`/tmp/wago-darwin-weighted-173.cpu`, `/tmp/wago-darwin-weighted-173.tsv`,
`/tmp/wago-darwin-weighted-173-top.txt`, and
`/tmp/wago-darwin-weighted-173-audit.txt`.

A follow-up cold-path diagnostic compared the *same* standard-Go public caller
with `GOGC=100` and `GOGC=off` set in separate fresh processes. In 15 pairs
per reconstructed local ID, Go 1.27.1 on Darwin ARM64, GC-off/default
geometric ratios were 0.9983 for compile and 1.0003 for peak RSS; native image
sizes matched. The result does not establish small differences and does not
qualify exact native bytes, execution or giant inputs. It indicates that the
warm profile's large GC-related poller stacks are not evidence of a large
cold-cohort opportunity from changing GC policy. This was an environment-only
diagnostic, not a proposal to mutate a caller's GC settings. The host was not
isolated from unrelated activity; local hashes do not prove historical artifact
identity. The shared host lock covered capture. Raw data and summary are
`/tmp/wago-gogc-switch-173.jsonl` and
`/tmp/wago-gogc-switch-173-summary.json`.

## Process startup stages

`startup-stages.go.txt` and `startup-stages.py` use the same executable in
fresh processes to stop after package initialization, input read, runtime
configuration, or public compilation. Copy the Go source to a `.go` path,
build it and run the driver under the shared host lock. The rotating phase
order and per-artifact SHA checks are part of the measurement.

For Linux ARM64, build the same Go source for Linux and build the small
`linux-tinygo-rss/launcher.c.txt` launcher for the target host. Run
`startup-stages-linux.py` with the manifest, binary, launcher, output path and
pair count. Each sample uses the launcher's `wait4` high-water mark, rotating
phase order and verifying each input hash. This diagnostic does not collect
the additional in-process `VmHWM` observations used in the Linux comparison
driver, and is not interchangeable with that driver's peak measurement.

On standard Go 1.25.8 Linux ARM64 in Docker, branch `e1b5b48ba`, nine fresh
processes per phase per reconstructed workload gave mean workload-median
RSS of 4.883 MiB at initialization, 4.882 MiB after reading the artifact,
4.885 MiB after configuring the runtime, and 6.024 MiB after compile and
close. All 6,228 samples completed and all 173 artifact hashes matched. The
initialization figure is from a diagnostic binary linked with the compile API;
its layout and `wait4`-only measurement differ from the main comparison
caller. The phases run in separate processes, so differences are not additive
allocation measurements. They show that fixed process residency warrants
investigation alongside backend scratch; they do not identify its cause or
prove a lower bound for other toolchains. The host was on AC with a busy VM,
browser and other activity. Build and capture used the shared host lock.
Raw samples: `/tmp/wago-linux-startup-stages-173-v2.jsonl`; binary SHA-256
`53ebddf0f5555a7d7ec5071f47984f41a09d69bee5f68be5f0aee81064dfce27`.

Nine fresh samples per phase for each of the 173 reconstructed local IDs on
Darwin ARM64, standard Go 1.27.1 and one worker gave mean workload-median peak
RSS of 5.173 MiB after package initialization, 5.204 MiB after input read,
5.258 MiB after configuration and 6.473 MiB after compilation. These are
separate fresh processes using a diagnostic caller; they are not an additive
allocation breakdown or directly interchangeable with the other caller's
main-versus-branch numbers. However, its initialization phase alone exceeds
31% below the same-caller main mean of approximately 6.96 MiB (4.80 MiB).
A separate `GODEBUG=inittrace=1` run recorded only about 32 KiB allocated by
the ARM64 backend's package initializer; heap allocation is not RSS or mapped
text residency. This points to fixed process/runtime and linked-code residency
as well as startup data. The host was not isolated from unrelated activity.
Raw samples and trace are `/tmp/wago-startup-stages-173.jsonl` and
`/tmp/wago-inittrace.txt`.
