# Packed ARM64 corpus adapter

This experiment builds a standard Go 1.27.4 executable for the 145 core Wasm reactors in the wasm.fyi corpus. It includes the compiler's rolling file-backed code staging, a linker profile that places code and metadata used together near each other, and a Linux executable entry point for its page plan.

## Bounded-memory configuration

Build the single-executable configuration with standard Go 1.27.4 and run a wasmbench prepare message on Linux ARM64. The build requires `llvm-mc` and `llvm-objcopy` on PATH. The host kernel needs 4 KiB pages and userfaultfd write-protect registration support.

```sh
python3 build.py --bounded-memory ./wago-bounded.elf
python3 run.py --bounded-memory ./wago-bounded.elf prepare.json steady --artifact workload.wasm
python3 check_zero_fill.py --bounded-memory ./wago-bounded.elf
```

The launcher selects guard-page bounds checks for modules with no imports and one defined, unshared 32-bit memory with an explicit maximum. It selects explicit bounds checks for other modules. Both paths run in the same executable. In the guard-page path, Linux reserves about 8 GiB of virtual address space for a memory and commits physical pages on demand. Reusing a cached reservation restores its guard owner before the next instance starts.

### Validation of structured control in scalar runs

The validator continues scanning through empty blocks, loops, and conditionals, including branches to labels with no operands. The general validator handles control instructions that require other stack signatures.

In the first 580 fresh Linux ARM64 processes, the bounded engine averaged 2,880 KiB peak RSS and reached 3,060 KiB. In a repeat with the same executable and launcher settings, PCRE2 instantiation reached 3,076 KiB and Cholesky steady execution reached 3,072 KiB. Both reached or exceeded the strict 3 MiB cap. The host recorded battery power during these measurements and the paired timing runs. The separate validator peaked at 2,476 KiB. Each of the 145 workloads passed its result checks. The table compares this build with main at `5771e817f`. Latency changes give each workload equal weight. Engine timings combine two balanced runs with opposite initial launch orders.

| Phase | Latency change | 95% interval |
| --- | ---: | ---: |
| Decode and validate | −17.36% | −18.79% to −15.97% |
| Compile | −3.09% | −4.04% to −2.10% |
| Instantiate | +30.11% | +24.79% to +35.44% |
| First invocation | −4.43% | −6.40% to −2.28% |
| Steady execution | −5.97% | −7.71% to −4.20% |

The 15 modules over 8 KiB took 2.50% longer to compile (95% interval +1.18% to +4.08%). First invocation on that subset changed by −0.29% (−2.88% to +2.76%).

### Compiler worker storage

The bounded build gives each compiler worker space for the first 16 trap-site records, shared in groups of four among trap kinds. The serial hint scanner keeps short global-score arrays in its workspace and allocates a local-event tape only when at least one function needs interval data.

In a standard Go ARM64 allocation profile covering one compilation of each of the 145 modules, this reduced allocations from 14,941 to 14,099 and allocated bytes from 4,496,720 to 4,481,416. All 145 native-code outputs matched the preceding compiler byte for byte.

For modules over 8 KiB and up to 32 KiB, the launcher retires pages at compiler entry and when emission finishes. For modules over 32 KiB and below 64 KiB, it retires pages at backend entry and when emission finishes. A combined test of these settings reached 3,028 KiB across 580 Linux ARM64 process lifetimes. Two timing runs compared main with the same executable and settings, reversing the initial launch order. Across 20,864 launches, equal-weight workload averages gave 1.44% faster compilation (95% interval 0.42–2.43% faster), 1.89% faster first invocation (3.90% faster to 0.19% slower), and 5.11% faster steady execution (3.28–6.87% faster). Instantiation took 36.16% longer. The 15 modules over 8 KiB took 3.41% longer to compile and 2.88% longer on first invocation. The standalone validator reproduced its qualified executable byte for byte.

### Low-memory reactor startup

The bounded adapter links the Go heap counter separately from the optional binary-format and CPU profile collectors. It initializes the LLVM IR output normalizer on the first request that uses it. The core reactor verifies each artifact with SHA-256 and writes the prepare response directly to stdout.

For modules up to 8 KiB, the launcher retires compiler entry pages while keeping the first selected type-metadata range resident. It retains file-backed output during emission for code sections up to 64 KiB and uses rolling reclamation for larger code sections.

On AC-powered Linux ARM64, the bounded executable built from `eebd2501f` averaged 2,849 KiB peak RSS across 580 fresh processes (145 workloads × four phases). Its maximum was 3,044 KiB. Each of two separate timing runs compared the executable with main at `5771e817f` across 10,432 verified launches. Both recorded a maximum of 2,952 KiB for the candidate using Linux `wait4`.

| Latency change from main | First run | Opposite launch order |
| --- | ---: | ---: |
| Compile | +1.71% | +1.62% |
| Instantiate | +35.18% | +37.73% |
| First invocation | −0.14% | +0.48% |
| Steady execution | −4.76% | −3.80% |

Both compile estimates indicate a slowdown. The 15 modules over 8 KiB took 6.10% and 5.74% longer to compile in the two runs. The 95% intervals for first invocation include zero in both orders. The separately measured standalone validator was byte-identical to the earlier bounded build and took 15.66% less time than main.

### Earlier file-backed code emission measurements

The previous bounded-memory preset let modules with code sections up to 256 KiB keep file-backed staging pages resident through emission when their generated code qualifies for a mapped buffer. Larger code sections retain rolling reclamation. The largest code section tested in the corpus was 178,055 bytes.

Seven of the 145 modules meet the backend’s function-body and staging-capacity thresholds. In an AC-powered Linux ARM64 comparison with rolling reclamation, keeping the staging pages resident reduced first-invocation latency by 2.89% on those seven modules (95% interval 1.39–4.14% faster). Compilation took 0.33% less time (0.84% faster to 0.24% slower). The full-corpus physical peak was 3,700 KiB with either policy. PCRE2’s peak rose from 3,048 to 3,072 KiB.

An independent two-executable comparison on AC measured compile time within 0.21% of main (paired 95% interval 1.39% faster to 1.00% slower). Fresh first invocation took 0.60% longer (1.74% faster to 3.07% slower), steady execution took 3.53% less time, and instantiation took 36.75% longer. The 15 larger workloads took 6.30% longer to compile.

A second configuration retired pages at compiler entry for modules up to 8 KiB and used rolling staging for code sections above 64 KiB. All 580 phase traces stayed under 3 MiB, peaking at 3,060 KiB. A four-executable comparison measured compilation 11.30% faster than main. With two executables and reversed workload traversal, the same configuration took 6.40% longer than main (5.25–7.53% longer). This configuration remains experimental.

### Practical RSS and latency with rolling reclamation

The previous practical launcher kept compiler entry pages resident longer for modules up to 8 KiB. Against main at `5771e817f`, a battery-powered Linux ARM64 comparison across 145 workloads measured compile **2.11% faster** (paired 95% interval 0.93–3.32% faster) and steady execution **4.95% faster** (2.99–6.82% faster). Instantiation took **35.96% longer**, and the 15 modules larger than 8 KiB took **5.90% longer to compile**. The first invocation in a fresh process took **0.51% longer** across the full corpus (1.73% faster to 2.83% slower) and **7.09% longer** on the 15 larger workloads (3.04–11.93% slower). The median of three first-call scenario samples per process was 0.61% faster across the full corpus (2.94% faster to 2.17% slower). Across 580 separate phase traces, the highest physical RSS was 3,700 KiB. The highest wait4 RSS was 3,624 KiB across 5,216 candidate launches, down from 10,228 KiB on main. All workload checks passed.

### Compact optimization catalog with early page retirement

The compiler binds its 128 ARM64 optimization switches directly to immutable catalog entries. Construction takes four allocations, down from 133. Public catalog queries continue to return independently owned definitions.

On the 145 wasm.fyi workloads, the bounded-memory build reached 3,036 KiB across 580 traced engine processes and 3,012 KiB across 5,216 separate timing processes. All workload oracles passed. The table shows geometric mean phase latency and maximum observed phase RSS. Standalone validation uses the same validator image as the preceding revision.

| Phase | Main | Compact catalog | Paired change (95% interval) | Peak RSS, main → compact |
| --- | ---: | ---: | ---: | ---: |
| Validate | 47.229 µs | 39.865 µs | −15.66% (−16.88% to −14.42%) | 3,120 → 2,488 KiB |
| Compile | 346.958 µs | 344.924 µs | −0.59% (−1.79% to +0.66%) | 9,468 → 3,024 KiB |
| Instantiate | 3.171 µs | 4.104 µs | +29.43% (+23.40% to +35.64%) | 10,340 → 3,024 KiB |
| First invocation | 62.813 µs | 60.909 µs | −3.03% (−5.36% to −0.54%) | 9,352 → 3,036 KiB |
| Steady execution | 35.624 µs | 33.631 µs | −5.59% (−7.46% to −3.67%) | 9,368 → 3,032 KiB |

The timing run compared main at `5771e817f` on the same AC-powered ARM64 vCPU. Compile timing was inconclusive across the full corpus. The 15 modules over 8 KiB compiled 4.61% slower on average (95% interval +3.21% to +6.18%).

An independent 10,432-launch repeat on battery power with the public compact catalog build measured compile +4.62% versus main (paired 95% interval +3.53% to +5.74%), instantiate +33.87%, first invocation −1.29% (−3.94% to +1.79%), and steady execution −4.41% (−6.26% to −2.47%). The 15 modules over 8 KiB compiled 7.37% slower. All 5,216 candidate processes passed with a maximum wait4 RSS of 2,988 KiB. The compile latency goal remains open.

### Measurements before catalog compaction

On the 145 wasm.fyi workloads, the launcher selected guard pages for 102 modules and explicit checks for 43. All 580 traced engine processes passed their workload checks and stayed below 3 MiB. The largest trace was 3,056 KiB. The maximum lifetime RSS in 5,216 additional timing processes was 3,012 KiB. RSS includes the engine child and excludes the launcher.

| Phase | Main latency | Bounded-memory latency | Paired change (95% interval) | Peak RSS, main → bounded |
| --- | ---: | ---: | ---: | ---: |
| Standalone validation | 47.229 µs | 39.865 µs | −15.66% (−16.88% to −14.42%) | 3,120 → 2,488 KiB |
| Compile | 253.371 µs | 235.483 µs | −7.06% (−8.76% to −5.36%) | 9,468 → 3,052 KiB |
| Instantiate | 2.438 µs | 3.043 µs | +24.79% (+19.76% to +30.14%) | 10,340 → 3,056 KiB |
| Actual first invocation | 55.369 µs | 53.263 µs | −3.80% (−5.95% to −1.52%) | 9,352 → 3,052 KiB |
| Steady execution | 34.027 µs | 32.387 µs | −4.82% (−6.66% to −2.92%) | 9,368 → 3,056 KiB |

Timings compare with main at `5771e817f` on AC-powered Linux ARM64, with the same Go toolchain and one vCPU. Each workload has equal weight. Standalone validation uses the separate validator build below. In the focused 24-launch samples, JSON-AS SIMD's first call took 26.1% longer and its steady execution took 9.5% less time. PCRE2 compilation took 1.4% longer.

A separate two-arm run repeated the comparison with the same executables, reversed workload traversal and alternating launch order. Compile took 229.997 → 244.700 µs (+6.39%, paired 95% interval +5.14% to +7.70%). Instantiate took 2.203 → 3.051 µs (+38.47%), first invocation took 53.564 → 53.385 µs (−0.34%, interval −2.63% to +2.05%), and steady execution took 34.051 → 32.738 µs (−3.86%, interval −5.68% to −2.04%). The maximum lifetime RSS across its 5,216 candidate processes was 3,012 KiB. Both batches support the steady-execution gain and the RSS bound. The compile result changed direction between batches.

## Build and run with explicit bounds checks

From this directory, build the corpus adapter using the Wago checkout and the included wasmbench protocol and collector sources. Put `llvm-mc` and `llvm-objcopy` on PATH to assemble the Linux entry point.

```sh
python3 build.py ./adapter.elf
```

The source archive contains the 47 harness inputs listed in `inputs.json` plus their license and notice. Pass `--harness /path/to/wasmbench` to use a matching checkout. The builder checks the source fingerprints in `inputs.json`, builds the linker for the host, and cross-compiles the reactor for Linux ARM64. It applies the source and linker patches in a temporary directory. Dependency paths recorded in the executable are relative so two checkout locations can produce the same image.

On Linux ARM64, supply the wasmbench JSON prepare message for a workload and the matching module. The driver passes the adapter a compact request and relays its JSON responses. The adapter checks the module digest and verifies the returned values or memory against the workload oracle.

```sh
python3 run.py ./adapter.elf prepare.json steady --artifact workload.wasm
```

The supported scenarios are `compile`, `instantiate`, `first-call` and `steady`. To integrate with another supervisor, use `request.encode` for standard input and `configure.process_environment` for the child environment. The latter reads the module length and its code and data section sizes. Measure the engine child when comparing against another engine.

For standalone validation, build the validator and pass it the same prepare request. It checks the artifact digest, then times decoding and validation with one worker. Its Linux entry point limits read fault-around on read-only data.

```sh
python3 build.py --validator ./validator.elf
python3 run.py ./validator.elf prepare.json validate --artifact workload.wasm
```

## Apply a measured page plan

The default build installs the included plan after it checks the ELF layout. Use `python3 build.py --raw ./adapter.elf` to obtain an executable with an empty retirement table for calibration. A fitted plan supplies a layout fingerprint, `retire.json` for compiler stages, and `entry.json` for startup. With LLVM's `llvm-mc` and `llvm-objcopy` on PATH, seal the image before running it.

```sh
python3 seal.py ./adapter.elf /path/to/measured-plan ./adapter-packed
```

The seal checks allocated ELF sections against the profile, installs the bounded ranges, and assembles an entry point that initializes Linux userfaultfd registration before entering the Go runtime. The measured configuration uses 4 KiB pages and a kernel that supports its write-protect registration mode. A change to the linker, program layout, or compiled source requires checking the fit again.

The launcher releases consumed input and emitted code pages in windows. For modules above 8 KiB and below 64 KiB it releases compiler image pages at backend entry and after emission. At 128 KiB and above, modules with substantial code keep the early emission pages until the midpoint cut. The private initializer path disables anonymous page reclamation for bulk zero fills after installing a file-backed linear memory view.

On Linux ARM64, run the zero-fill regression with WABT's `wat2wasm` on PATH. It exercises fresh and reused instances, checks both ends of a 320 KiB fill, and verifies that nonzero file initializer bytes stay zero after the fill.

```sh
python3 check_zero_fill.py ./adapter.elf
```

## Measurements on the 145 wasm.fyi workloads

The standalone validator used Go 1.27.4 on AC-powered Linux ARM64 with one vCPU and 4 KiB pages. Against main at `5771e817f`, geometric mean decode-and-validate time fell from 47.23 to 39.87 µs. The paired per-workload estimate was −15.66% (95% interval −16.88% to −14.42%). Validation peak RSS fell from 3,120 to 2,488 KiB. Both validators ran with the public launcher's `GOMAXPROCS=1` and `GODEBUG=disablethp=1`.

Across 580 fresh packed engine processes on the same corpus, peak RSS was 3,060 KiB for compilation, 3,044 KiB for instantiation, 3,048 KiB for the first invocation and 3,044 KiB for steady execution. PCRE2 produced all four peaks. All 145 workloads passed their scenario checks. RSS includes the full engine process and excludes the launcher.

In the separate balanced timing run, all 5,216 processes using the public preset had a lifetime RSS below 3 MiB. The maximum reported by Linux wait4 was 2,996 KiB. Per-phase latency on this run was:

| Phase | Main | Packed | Change (95% interval) |
| --- | ---: | ---: | ---: |
| Compile | 245.25 µs | 213.99 µs | −12.75% (−13.81% to −11.65%) |
| Instantiate | 2.329 µs | 2.103 µs | −9.68% (−12.26% to −6.99%) |
| Actual first invocation | 54.85 µs | 54.02 µs | −1.52% (−3.77% to +0.77%) |
| Steady execution | 33.905 µs | 33.998 µs | +0.27% (−0.79% to +1.26%) |

The timing experiment gave each workload equal weight. In 24 focused launches PCRE2 compilation took 1.60% longer and its first invocation took 3.67% longer. JSON-AS SIMD's first invocation took 9.64% longer. The steady execution interval spans zero.

The Go linker patch includes portions of the Go toolchain under its BSD license in `GO-LICENSE.txt`. The wasmbench adapter carries its Apache license and attribution in `adapter/LICENSE` and `adapter/NOTICE`.
