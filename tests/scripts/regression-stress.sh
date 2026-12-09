#!/usr/bin/env sh
# Scheduled/local Regression stress matrix. Override WAGO_STRESS_COUNT and
# WAGO_STRESS_FUZZTIME for a shorter developer smoke run.
set -eu

count=${WAGO_STRESS_COUNT:-20}
fuzztime=${WAGO_STRESS_FUZZTIME:-30s}

# Select explicit checks on Linux AMD64 for both the parent and its isolated tests.
for procs in 1 2 4; do
	GOMAXPROCS="$procs" WAGO_BOUNDS= \
		go test -tags=wago_regalloccheck,wago_no_guardpage -count="$count" -shuffle=on ./src/wago \
		-run '^TestRuntimeRegressionPort(Concurrent|MemoryReuse|Reused|FailedInstantiation|Traps|ResourceFootprint)'
done

WAGO_REGRESSION_PRESERVE_KNOBS=1 \
	WAGO_INLINE=0 \
	WAGO_REG_MERGE=0 \
	WAGO_LOOP_PRECHECK=0 \
	WAGO_PREPARED_CALL=0 \
	WAGO_DIRECT_PREPARED=0 \
	WAGO_BOUNDS= \
	go test -tags=wago_regalloccheck,wago_no_guardpage -count=3 -shuffle=on ./src/wago -run '^TestRuntimeRegression'

WAGO_BOUNDS=signals \
	go test -count=3 -shuffle=on -tags wago_regalloccheck,wago_guardpage ./src/wago -run '^TestRuntimeRegression'

go test -tags=wago_regalloccheck ./tests/support/regressioncorpus -run '^$' -fuzz '^FuzzValidateRelativePathAndRustScannerDoNotPanic$' -fuzztime="$fuzztime"
go test -tags=wago_regalloccheck ./tests/tools/regression-corpus -run '^$' -fuzz '^FuzzNormalizeWABTJSONDoesNotPanic$' -fuzztime="$fuzztime"
go test -tags=wago_regalloccheck ./src/wago -run '^$' -fuzz '^FuzzSpecTrapMatchingDoesNotPanic$' -fuzztime="$fuzztime"
go test -tags=wago_regalloccheck ./src/wago -run '^$' -fuzz '^FuzzRegressionEmbenchenSliceBounds$' -fuzztime="$fuzztime"
