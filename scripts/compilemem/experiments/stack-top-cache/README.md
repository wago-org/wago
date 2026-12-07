# ARM64 operand-stack top cache experiment

The adjacent `stack-top-census` overlay counted 373,259 calls to `back` across
173 locally reconstructed workloads. Of 337,442 nonempty calls, 180,498
requested the same node ID as the preceding nonempty call. These are dynamic
counts from an instrumented binary, not a timing measurement.

This overlay caches the previous ID and pointer, invalidating both when the
stack is reset or its arena is released. It increases `stack` from 56 to 72
bytes; the overlay adjusts the size assertion to reflect that prototype. The
ARM64 backend, public runtime, and ARM64 regalloc-check tests passed with the
overlay.

On Darwin ARM64 with Go 1.27.1, 15 alternating fresh-process pairs per workload
against production commit `ad8e51742` gave a 0.9920 geometric mean compile
time ratio and a 1.0043 mean peak RSS ratio. Native image sizes matched. The
reconstructed artifacts are not a verified historical wasm.fyi bundle, and
this small signal is susceptible to host noise. The cache was not adopted: it
offers little progress toward the compile target while RSS moved upward.
