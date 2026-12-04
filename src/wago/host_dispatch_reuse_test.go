package wago

import "testing"

func TestClosedHostDispatchSlotsAreReused(t *testing.T) {
	rt := NewRuntime()
	defer rt.Close()

	newOwner := func() *HostFuncRef {
		t.Helper()
		owner, err := rt.NewHostFuncRef(func(HostCall) {}, FuncSig{})
		if err != nil {
			t.Fatal(err)
		}
		return owner
	}

	// This public externref is live while host dispatch slots are reused.
	token, err := rt.refStore.issueExternref("kept")
	if err != nil {
		t.Fatal(err)
	}
	held := newOwner()
	if err := held.attachImporter(rt.refStore, FuncSig{}, nil, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := held.Close(); err == nil {
		t.Fatal("host owner closed while its importer was live")
	}

	for range 1024 {
		owner := newOwner()
		index := owner.dispatchIndex | hostFuncRefDispatchBit
		if got := rt.refStore.hostFuncRef(index); got != owner {
			t.Fatalf("dispatch %x resolved to %p, want %p", index, got, owner)
		}
		if err := owner.Close(); err != nil {
			t.Fatal(err)
		}
		if got := rt.refStore.hostFuncRef(index); got != nil {
			t.Fatalf("closed owner still resolves at dispatch %x", index)
		}
	}
	if size := len(rt.refStore.externrefs); size != 3 {
		t.Fatalf("reference slot count = %d, want three slots", size)
	}
	if got := rt.refStore.hostFuncRef(held.dispatchIndex | hostFuncRefDispatchBit); got != held {
		t.Fatal("recycling removed a live host owner")
	}
	if value, ok := rt.refStore.resolveExternref(token); !ok || value != "kept" {
		t.Fatalf("public externref = %v, %v", value, ok)
	}
	held.detachImporter()
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
}
