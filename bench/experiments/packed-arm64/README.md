# Packed ARM64 corpus adapter

This experiment builds a standard Go 1.27.4 executable for the 145 core Wasm reactors in the wasm.fyi corpus. It includes the compiler's rolling file-backed code staging, a linker profile that places code and metadata used together near each other, and a Linux executable entry point for its page plan.

## Build and run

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
