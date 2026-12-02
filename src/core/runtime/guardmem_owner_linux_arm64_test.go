//go:build wago_guardpage

package runtime

import "testing"

func TestReusedGuardedMemoryOwnsItsTraps(t *testing.T) {
	primary, err := NewJobMemoryGuarded(wasmPageBytes, wasmPageBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	secondary, err := AcquireJobMemoryGuarded(wasmPageBytes, wasmPageBytes)
	if err != nil {
		t.Fatal(err)
	}
	secondary.SetGuardOwner(primary.LinMemBase())
	base := secondary.reserveBase
	if err := ReleaseJobMemory(secondary); err != nil {
		t.Fatal(err)
	}

	reused, err := AcquireJobMemoryGuarded(wasmPageBytes, wasmPageBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer ReleaseJobMemory(reused)
	if reused.reserveBase != base {
		t.Fatal("expected the cached reservation")
	}
	guardRegionMu.Lock()
	defer guardRegionMu.Unlock()
	for _, region := range guardRegions {
		if region.start == base {
			if region.ownerLinMem != reused.LinMemBase() {
				t.Fatalf("reused guard owner = %#x, want %#x", region.ownerLinMem, reused.LinMemBase())
			}
			return
		}
	}
	t.Fatal("cached reservation is absent from the guard registry")
}
