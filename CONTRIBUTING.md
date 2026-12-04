# Contributing

Thank you for helping with wago! Please keep each
change small, tested, and easy to review.

I'd reccomend starting with [README.md](README.md)

## Before You Start

`wago` supports Go **1.22+** and uses [just](https://just.systems/) **1.43+**
for developer commands. Its first-class targets are linux/amd64,
linux/arm64, linux/riscv64, darwin/amd64, darwin/arm64, windows/amd64, and
windows/arm64. CI, release assets, and conformance gates cover these targets. Linux/riscv64 uses
the native RISE runner and standard Go builds. See
[FEATURES.md](FEATURES.md) for feature-level platform support.

Read these files before you plan feature work:

- [FEATURES.md](FEATURES.md) lists implemented and unsupported features.
- [ROADMAP.md](ROADMAP.md) lists the current priorities.
- [ARCHITECTURE.md](ARCHITECTURE.md) explains the main compiler and runtime
  parts.

## Set Up a Checkout

```bash
git clone https://github.com/wago-org/wago
cd wago
just test
just build
./wago version
just build runtime standard
./wago-runtime-standard-normal version
just install hooks
```

Run `just install` to install the manager built from the current checkout's
`HEAD`. It does not fetch a release or clone the repository. Set
`WAGO_MANAGER_PATH` to install an existing manager binary instead. Set
`WAGO_MANAGER_SOURCE` with it when the matching source is in another directory.

`wago` is the manager command. `wago-runtime-standard-normal` is the standard
runtime command. The optional hook formats staged Go files. Review and stage
its changes before you commit again.

`cli/wago-installer` is a nested Go module so its `@latest` version is not
selected from Wago runtime tags. Before a beta or stable release, set its Wago
requirement and the matching `go.work` replacement to the release version. The
release workflow checks both values and publishes
`cli/wago-installer/<version>` with the qualified Wago release tag.

The benchmark suite is a separate Go module:

```bash
cd bench
go test ./...
go test -bench .
```

### Build a lower-RSS TinyGo runtime on ARM64

Use a writable TinyGo 0.43.0 SDK for this build. The runtime patch makes
interior task stack pages resident on demand. The collector scans the active
task from the saved stack pointer and continues to scan suspended tasks normally.
The patch supports the cooperative scheduler on macOS and Linux ARM64.

```bash
scripts/patch-tinygo-043-arm64.sh
TINYGO_STACK_SIZE=128KB TINYGO_OPT=s \
  TINYGO_EXTRA_TAGS=wago_lazy_task_stack,wago_active_task_scan,wago_tinygo_finalizers \
  just build runtime standard tinygo
```

On Linux ARM64, omit `wago_tinygo_finalizers` to use heap-backed native-code
staging, as in the Linux task-stack comparison. For an embedding application,
pass the matching build tags directly to TinyGo with `-scheduler=tasks` and
`-stack-size=128KB`. The regular release and CI builds use their existing SDK
and settings.

## Use Repository Worktrees

You can create additional Git worktrees under `.worktrees/`
From the repository root, create a branch and worktree with:

```bash
git fetch origin
git worktree add .worktrees/<name> -b <branch> origin/main
```

Remove the worktree when the work is finished:

```bash
git worktree remove .worktrees/<name>
git worktree prune
```

Release and canary workflows build Linux/riscv64 assets on the native RISE
runner. `scripts/setup-riscv64-go.sh` installs and verifies the pinned Go
archive. Each riscv64 artifact contains the manager, installer, standard/normal
runtime, minimal/normal runtime, and their SHA-256 checksums. TinyGo runtimes
are unavailable on this target. `scripts/check-riscv64-cli.sh` runs native
manager and standalone qualification before either artifact set is uploaded. Run
`tests/scripts/build-release-assets.sh` when changing the asset set. Publication requires every platform's build and
smoke checks; the publish job uploads the qualified files without rebuilding.

## Make a Change

- Prefer the existing design over a new abstraction.
- Keep generated machine-code changes narrow and cover them with tests.
- Decode, validate, and compile a WebAssembly feature completely. Otherwise,
  reject it with a clear error.
- Return errors for bad public API input. Do not panic.
- Keep the no-cgo runtime boundary unless a design note explains the change.
- Use short comments. Add doc comments for exported API and for non-obvious
  compiler or runtime code.

For a new opcode or module feature:

1. Decode the feature.
2. Validate it against the WebAssembly type rules.
3. Compile it completely or reject it clearly.
4. Test successful execution and failure or trap behavior.
5. Update [FEATURES.md](FEATURES.md) and [ROADMAP.md](ROADMAP.md) when support
   status changes.

Take extra care in runtime code. It crosses into native execution.

- Check bounds before you write shared buffers.
- Keep memory-map permissions and cleanup paths easy to inspect.
- Return Go errors for traps and bad instantiate-time state.
- Add stress tests for stacks, memory, host calls, and traps.

## Test Your Change

Start with the smallest relevant test. `just test` correctness recipes enable
the debug allocation-transfer checker; `just test unit` also runs the ordinary
build. Raw `go test` needs `-tags=wago_regalloccheck` explicitly.
The production compiler policy audit rejects workload names and fingerprints
as optimization inputs. Its narrow RV64 metadata-accounting exception permits
name reads only to bound decoded storage and traversal; it does not permit
names to select lowering or optimizations.
Before you open a pull request, run:

```bash
go test ./...
go test -tags=wago_regalloccheck ./...
(cd bench && go test -tags=wago_regalloccheck ./...)
```

CI validates documentation for every change. Changes limited to Markdown,
`LICENSE`, or `docs/` paths skip the native code matrix; mixed or executable
changes run both documentation validation and the full matrix

The required `CI` check verifies every expected job even when an earlier job
fails. Cancelled workflow runs skip the aggregate and corpus-verification jobs
so superseded runs can release their concurrency slot for the latest commit.

macOS ARM64 native, corpus, conformance, and TinyGo CI jobs use the `macos-15`
hosted pool. Preserve ARM64 coverage and the required checks when changing pools.
TinyGo starts after the native, application-corpus, and Core 3 jobs finish so it
does not compete with those jobs for the capacity-constrained ARM64 pool.

Use the smallest fixture that proves new behavior. Prefer readable WAT in a
test or a small checked-in `.wasm` file under `tests/fixtures/wasm`. See
[tests/README.md](tests/README.md) for the complete test layout and fixture
provenance.

For TinyGo startup changes, test optimized release settings as well as the
default debug build. The release settings are
`-scheduler=tasks -stack-size=256KB -no-debug -opt=z`. Linux AMD64 uses
`-gc=precise`, and the other TinyGo release targets use `-gc=conservative`.
The task stack accommodates recursive compiler scans of nested Wasm control
flow. Use `TINYGO_OPT=2 just build runtime standard tinygo` to try a
speed-optimized local build. Darwin ARM64 runtime, release, and standalone
builds also enable LSE with `-llvm-features=+lse`.
Repeat `--version` and a real-module call in fresh processes; a single successful
start does not clear an intermittent initialization failure. CI runs this check
for the Minimal/Tiny CLI on its supported native targets. Shared ASCII name
checks in `internal/namecheck` are checked against the prior exact regex grammar
under standard Go; callers must retain their own length limits.

### WebAssembly Conformance

[SPECTEST.md](SPECTEST.md) records results against the official WebAssembly
testsuite. The WebAssembly 1.0 suite is vendored as the `tests/conformance/spec-v1` submodule
at a pre-reference-types revision. `TestSpecExec` runs its `assert_return` and
`assert_trap` assertions in isolated subprocesses. It needs the checked-out
submodule and WABT's `wast2json` on `PATH`.

`TestSpecExec` runs on linux/amd64, linux/arm64, and darwin/arm64. Regenerate
the WebAssembly 1.0 report when conformance changes:

```bash
git submodule update --init tests/conformance/spec-v1
WAGO_SPECTEST_WRITE=SPECTEST.md go test . -run TestSpecExec
```

The report's `note` column gives the first blocker for each file. A missing
opcode can block a whole module. Commit the regenerated report with the
conformance change.

The pinned WebAssembly 2.0 wrappers need WABT and `tests/conformance/spec-v2`. Run
`just test spec v2` when you change decoding, validation, linking, or execution
semantics.

## Measure Performance and Stress

`wago` is performance-sensitive. Run benchmarks when you change compiler,
runtime, call-boundary, or memory hot paths:

```bash
cd bench
go test -bench .
```

For changes to parsing, validation, code generation, instantiation, memory, or
host-call logging, test a larger or adversarial input as well as the small
fixture. For function-worker changes, include `BenchmarkValidateWorkers` or
`BenchmarkCompileFullWorkers` at a fixed `GOMAXPROCS`, with serial and parallel
allocation counts.

Use inputs with many functions, locals, parameters, results, blocks, or table
entries. Also cover large active data or element segments, deep or repeated
calls, long loops, repeated host imports, and memory access near bounds.

If a change can affect speed or memory use, include before-and-after numbers in
the pull request. If it affects only cold paths, say so. Do not accept an
unsupported WebAssembly feature just to improve an optimization result.

For synchronous host-boundary work, run `BenchmarkInvokeHostFuncDirect` and
`BenchmarkHostRoundtripLoop` in `./src/wago`, including the independent-instance
parallel cases. Compare counts on the same host-capable export and subtract the
matched guest-loop slope. Record each stage separately.
Also compare `BenchmarkInvokeCallerHostFuncDirect`,
`BenchmarkHostRoundtripLoopCaller`, `BenchmarkCallerGCLoop`,
`BenchmarkCallerDomainLoop`, and `BenchmarkCallerArity` when changing concrete
callback dispatch. Record medians and ranges, not just the fastest sample.
Run profiles and benchmarks without concurrent builds. The full race suite
starts many subprocesses; `GORACE=atexit_sleep_ms=0` avoids the race runtime's
fixed exit delay while retaining race checks.

## Make a Commit

Keep each commit small, measurable, and easy to review. A commit should do one
of these things:

1. Add a test that shows a missing behavior or regression.
2. Make a focused test pass with the smallest change.
3. Do both for one small topic when separate commits would add noise.

Each commit must have one topic. Keep decoder, validator, backend, runtime,
CLI, documentation, and benchmark changes separate unless the behavior needs
them together. Name the test, benchmark, fixture, or observable behavior that
proves the change. Avoid drive-by cleanup, broad formatting, unrelated renames,
and speculative refactors.

When practical, use this sequence:

1. Add the smallest test or fixture that fails for the missing behavior.
2. Make the smallest implementation change that makes the test pass.
3. Make a separate cleanup commit only when it is needed.

You can combine the first two steps when a separate failing state would not
help. State why in the commit message or pull request description.

Update the relevant developer or agent documentation when a commit changes
workflow, test, benchmark, review, unsafe/runtime rule, or performance or
memory expectation. If no documentation update is needed, say why in the
commit message or pull request description.

Use a short, specific subject such as `wasm: reject passive data segments` or
`runtime: reduce host-call buffer allocation`. Add this body when it helps a
reviewer:

```text
Why:
- what behavior, regression, or measurement motivated this

What:
- the focused code, test, or documentation change

Proof:
- the test, fixture, benchmark, or measurement

Docs:
- relevant documentation updated
- or: unchanged, no developer or agent workflow impact
```

Before you commit, confirm that the diff has one topic, the focused tests or
benchmarks pass, and hot-path or memory-sensitive changes include measurements
when practical. Confirm that unsupported WebAssembly behavior is rejected
clearly and that no unrelated formatting, rename, or cleanup is included.

## Write Docs and Open a Pull Request

Keep README examples runnable from a fresh checkout. Keep their fixtures in the
repository. Describe only supported behavior, not planned behavior.

Every pull request must follow the existing [Pull Request Template](.github/PULL_REQUEST_TEMPLATE.md)
Try to keep the diff as small as reasonably possible. It makes it easier to review.

## AI-Assisted Work

AI tools are allowed, but you own the patch. Add a short pull-request note that
states how you used them, such as drafting docs, generating tests, exploring an
approach, or reviewing code.

Before you submit AI-assisted work:

- Read every changed line and be able to explain it.
- Check edge cases, especially validation, traps, memory, and native code
  generation.
- Run the same tests you would run for handwritten code.
- Split broad generated output into small, reviewable commits or pull requests.
- Remove generated code that you do not fully understand.

For a large design change, open an issue first and describe the intended
behavior. A clear human explanation is more important than the first draft's
source.

For bounded offline operand inspection, see the [native comparison diagnostic](tests/tools/native-compare/README.md).
`just bench native-capture input.wasm snapshot.json`, `just bench native-compare before.json after.json`,
and `just test native-compare` use existing profile/source-map facilities and report coverage explicitly.
The entire diagnostic requires `wago_nativecompare`; the recipes supply that tag.
Ordinary broad builds, tests and install discovery exclude the command.

## Source Licensing

Wago source contributions use [MPL-2.0](LICENSE). Keep the MPL Exhibit A and
SPDX header on project code, and retain any existing third-party notices.
List contributor names in [NOTICE](NOTICE); imported fixtures and conformance
submodules keep their upstream terms.

Run `node scripts/license-headers.mjs --write` to add notices to new project
files and `just lint licenses` to check them. Only Wago-owned code receives headers. Configuration (including YAML and just
recipes), corpus inputs, guest programs and imported sources are excluded. When changing a generator, keep its checked-in outputs'
headers reproducible through `go generate ./...`.
