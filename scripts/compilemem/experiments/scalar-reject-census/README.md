# Scalar admission gate census

This diagnostic instruments the current ARM64 shared-scalar admission gate
and counts the first unsupported opcode reached by admission. Each function
attempt receives a mask: call = 1, loop = 2, memory = 4, float constant = 8,
bulk memory = 16, table mutation = 32. A zero mask means the attempt passes
this hint gate, not that scalar admission succeeds. Multiple bits may coexist.
Counters are process-global and the probe is valid only for one compilation
with one worker per process. Instrumentation changes the binary and is not a
timing measurement.

On the 173 reconstructed workload IDs, the census observed 1,043 function
attempts. Of these, 323 had a zero mask across 13 workloads; 649 had memory,
494 had loops and 418 had calls. These categories overlap and do not sum to
the total. Exactly 50 attempts had memory as the sole gate flag, and 29 had
only a loop flag. Among functions that reached scalar admission, no first
unsupported opcode was recorded; admission can still fail earlier for other
reasons, including signature and local limits. Counts are attempts across
workloads, not unique functions, and do not show which functions a broader
scalar compiler could safely or profitably handle. The local hashes do not
establish identity with the historical report bundle.

Run `generate.py`, build a public compiler caller with the resulting overlay,
and run `census.py` with a hash-verified manifest, the probe path and a new
output path. The output from this run was `/tmp/wago-scalar-reject-hints-173.json`
while available. The shared host lock covered the build and census.
