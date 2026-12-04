//go:build ((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package wago

import "testing"

func TestScalarSyncHostCallUsesOneScopedHandleAllocation(t *testing.T) {
	compiled := MustCompile(benchReturningImportModule())
	defer compiled.Close()
	instance, err := Instantiate(compiled, InstantiateOptions{Imports: testImports("env.f", slotHostFunc(func(_ HostModule, params, results []uint64) {
		results[0] = params[0] + 1
	}))})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if got, err := instance.Invoke("g", I32(1)); err != nil || len(got) != 1 || got[0] != 2 {
		t.Fatalf("warm host call = %v, %v", got, err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := instance.Invoke("g", I32(1)); err != nil {
			panic(err)
		}
	})
	if allocs > allocationBudget(1, 15) {
		t.Fatalf("scalar synchronous host-call allocations = %.1f, want at most %g", allocs, allocationBudget(1, 15))
	}
}

func TestTypedScalarSyncHostCallAllocatesNothing(t *testing.T) {
	compiled := MustCompile(benchReturningImportModule())
	defer compiled.Close()
	instance, err := Instantiate(compiled, InstantiateOptions{Imports: testImports("env.f", func(v int32) int32 { return v + 1 })})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if got, err := instance.Invoke("g", I32(1)); err != nil || len(got) != 1 || got[0] != 2 {
		t.Fatalf("warm typed host call = %v, %v", got, err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := instance.Invoke("g", I32(1)); err != nil {
			panic(err)
		}
	})
	if allocs > allocationBudgetByArch(0, 8, 4) {
		t.Fatalf("typed scalar synchronous host-call allocations = %.1f, want at most %g", allocs, allocationBudgetByArch(0, 8, 4))
	}
}
