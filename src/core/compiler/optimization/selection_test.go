package optimization

import (
	"sync"
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
)

func TestProposalBindingAvailability(t *testing.T) {
	installSelectionTestCatalog(t, []catalogEntry{
		{name: "scalar", architectures: nativeARM64},
		{name: "vector", architectures: nativeARM64, features: buildfeatures.SIMDBit},
	})

	scalar, vector := true, true
	var option Option
	specs := []BindingSpec{Bind("scalar", &scalar)}
	simd := buildfeatures.SIMD != 0
	if simd {
		specs = append(specs, BindOption("vector", &vector, &option))
	}
	bindings := NewBindings("test", specs...)
	values, snapshot := bindings.ValueSnapshot()
	infos, infoSnapshot := bindings.Snapshot()
	if snapshot != infoSnapshot || len(values) != len(infos) {
		t.Fatal("value snapshot differs from descriptive snapshot")
	}
	for _, info := range infos {
		if enabled, ok := values[info.Name]; !ok || enabled != info.On {
			t.Fatalf("value snapshot disagrees for %s", info.Name)
		}
	}
	overrides := map[string]bool{"vector": true}
	selection, err := bindings.ResolveSnapshot(overrides, Snapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !selection.Enabled("scalar") || selection.EnabledOption(option) != simd {
		t.Fatalf("selection does not match the registered bindings")
	}
	lease, err := bindings.Apply(overrides)
	if err != nil {
		t.Fatal(err)
	}
	lease.Restore()
	if _, ok := Lookup("test", "vector"); !ok {
		t.Fatal("portable configuration lost the vector option")
	}
}

func TestResolveSnapshotIsImmutableAndDoesNotInstallOverrides(t *testing.T) {
	a, b := true, false
	bindings := selectionTestBindings(t, &a, &b)

	selection, err := bindings.ResolveSnapshot(map[string]bool{"a": false, "b": true}, Snapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if selection.Enabled("a") || !selection.Enabled("b") {
		t.Fatalf("selection = a:%v b:%v", selection.Enabled("a"), selection.Enabled("b"))
	}
	if !a || b {
		t.Fatalf("resolve mutated bindings: a=%v b=%v", a, b)
	}

	bindings.Set("a", false)
	bindings.Set("b", true)
	if selection.Enabled("a") || !selection.Enabled("b") {
		t.Fatal("resolved selection changed after process defaults changed")
	}
}

func TestResolvedOptionUsesOwnedBitWithoutNameLookup(t *testing.T) {
	a, b := true, false
	selectionTestBindings(t, &a, &b)
	var optionA, optionB Option
	bindings := NewBindings("test",
		BindOption("b", &b, &optionB),
		BindOption("a", &a, &optionA),
	)
	selection, err := bindings.ResolveSnapshot(map[string]bool{"a": false, "b": true}, Snapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if optionA != bindings.Option("a") || optionB != bindings.Option("b") {
		t.Fatal("binding options disagree with catalog order")
	}
	if selection.EnabledOption(optionA) || !selection.EnabledOption(optionB) {
		t.Fatal("pre-resolved option disagrees with selection")
	}

	otherA, otherB := true, false
	other := selectionTestBindings(t, &otherA, &otherB)
	if selection.EnabledOption(other.Option("b")) {
		t.Fatal("selection accepted option owned by another binding catalog")
	}
	assertPanics(t, func() { bindings.Option("missing") })
}

func TestResolvedSelectionsAreIndependentAcrossConcurrentReaders(t *testing.T) {
	a, b := true, false
	bindings := selectionTestBindings(t, &a, &b)
	one, err := bindings.ResolveSnapshot(map[string]bool{"a": true, "b": false}, Snapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	two, err := bindings.ResolveSnapshot(map[string]bool{"a": false, "b": true}, Snapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				if !one.Enabled("a") || one.Enabled("b") {
					t.Errorf("selection one changed")
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				if two.Enabled("a") || !two.Enabled("b") {
					t.Errorf("selection two changed")
					return
				}
			}
		}()
	}
	wg.Wait()
}

func selectionTestBindings(t *testing.T, a, b *bool) *Bindings {
	t.Helper()
	installSelectionTestCatalog(t, []catalogEntry{
		{name: "a", architectures: nativeARM64},
		{name: "b", architectures: nativeARM64, defaultOff: true},
	})
	return NewBindings("test", Bind("a", a), Bind("b", b))
}

func installSelectionTestCatalog(t *testing.T, entries []catalogEntry) {
	t.Helper()
	oldDefinitions := definitions()
	oldEntries, oldArchitectures := catalogEntries, catalogArchitectures[nativeARM64]
	catalogEntries = entries
	catalogArchitectures[nativeARM64] = []string{"test"}
	catalog = newCatalog()
	t.Cleanup(func() {
		catalog, catalogEntries = oldDefinitions, oldEntries
		catalogArchitectures[nativeARM64] = oldArchitectures
	})
}
