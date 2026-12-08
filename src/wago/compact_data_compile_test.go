//go:build !wago_standalone

package wago

import (
	"bytes"
	"testing"

	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestLargeDataSegmentsRemainOwnedAfterCompilation(t *testing.T) {
	const count = 4096
	segments := make([][]byte, count)
	want := make([]byte, count)
	for i := range segments {
		want[i] = byte(i % 251)
		segments[i] = append([]byte{0, 0x41}, wasmtest.SLEB32(int32(i))...)
		segments[i] = append(segments[i], 0x0b, 1, want[i])
	}
	module := wasmtest.Module(
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 1})),
		wasmtest.Section(11, wasmtest.Vec(segments...)),
	)
	compiled, err := Compile(NewRuntimeConfig(), module)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	if len(compiled.Data) != count {
		t.Fatalf("public data count = %d, want %d", len(compiled.Data), count)
	}
	clear(module)
	for i := range compiled.Data {
		clear(compiled.Data[i].Bytes)
	}
	// A second compilation reuses the bounded decoder scratch where applicable.
	other, err := Compile(NewRuntimeConfig(), inputRetentionModule(16, 0, true))
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
	instance, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	got, ok := instance.Read(0, count)
	if !ok || !bytes.Equal(got, want) {
		t.Fatal("private execution data changed after source or public metadata mutation")
	}
}
