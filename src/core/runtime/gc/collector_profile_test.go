package gc

import "testing"

func TestNilCollectorProfile(t *testing.T) {
	var collector *Collector
	if got := collector.Profile(); got != ProfileSluice {
		t.Fatalf("nil profile = %v, want sluice", got)
	}
}
