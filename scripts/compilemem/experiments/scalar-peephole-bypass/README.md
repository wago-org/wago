# Restricted scalar peephole bypass

This overlay considers skipping the native peephole scan for admitted scalar
leaves with no conditional or comparison, no frame use, stack fence, host
adapter, interrupt, module-global pins, cached memory register, compaction,
indexed-base reuse, or diagnostic build. The tightened version also excludes
phase padding. This is a prototype rather than a complete semantic proof: the
full set of encoder products and finalizer metadata must be considered before
such a bypass could be used in production.

The original overlay passed the shared compiler, ARM64 backend and public
runtime suites. It matched the preceding branch's native image hashes and
sizes in 352 comparisons across the 173 reconstructed IDs, two local-score
stress inputs and one giant input, under default and explicit bounds. Fifteen
and 30 alternating fresh-process pairs per workload with Go 1.27.1 on Darwin
ARM64, one worker and `GOMAXPROCS=1`, gave candidate/control geometric compile
ratios of 1.0036 and 0.9937, with mean peak RSS ratios of 1.0006 and 1.0001.
The many-functions workload had median compile ratios 0.9384 and 0.9351.
Host activity and binary layout limit the precision of these small cohort
movements; native sizes matched in the timing screens.

After tightening the gate to exclude phase padding and diagnostics, an audit
overlay ran the original peephole pass on every eligible function and checked
that the native bytes were unchanged. The shared compiler, ARM64 backend and
public runtime suites passed, and the 173-ID audit found 300 eligible attempts
in one workload, with no byte changes. The timing and image captures above are
for the earlier, less restrictive gate, not this final audit variant. The
concentrated coverage does not justify the additional proof and maintenance
burden for the requested broad goals, so neither overlay was adopted. Exact
metadata, full feature profiles and execution were not independently qualified.
Local hashes do not establish identity with the historical report bundle.

Run `generate.py` for the timing overlay and `generate.py --audit` for the
differential overlay. `audit.py` consumes an audit probe and a hash-verified
manifest. Captures and audit are `/tmp/wago-scalar-bypass{,-repeat}-173.jsonl`,
`/tmp/wago-scalar-bypass-image-parity.json`, and
`/tmp/wago-scalar-bypass-audit-173.json` while available. The shared host lock
covered builds, tests and captures.
