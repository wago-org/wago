//go:build darwin && arm64 && !tinygo

package runtime

import (
	"bytes"
	"testing"
)

func TestDarwinStreamedCodeStaging(t *testing.T) {
	b, err := NewDeferredCompilerCodeBuffer(9<<20, 9<<20, 32, true)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if !b.StreamingStaging() {
		t.Skip("file-backed staging is unavailable")
	}
	var want []byte
	for _, n := range []int{3, 200 << 10, 80 << 10, 300 << 10, 31, 7 << 20} {
		part := make([]byte, n)
		for i := range part {
			part[i] = byte(i*29 + len(want))
		}
		if err := b.AppendStreamed(part); err != nil {
			t.Fatal(err)
		}
		want = append(want, part...)
	}
	start, pending := b.PendingStaging()
	if !bytes.Equal(pending, want[start:]) {
		t.Fatal("pending suffix differs from appended data")
	}
	if err := b.FlushStreaming(); err != nil {
		t.Fatal(err)
	}
	if got := b.Bytes(); !bytes.Equal(got, want) {
		t.Fatal("flushed image differs from appended data")
	}
	// Relocations write through the mapping; the duplicated descriptor must
	// observe them even after retirement and transfer.
	b.Bytes()[17] ^= 0x5a
	want[17] ^= 0x5a
	if !b.BeginStagingFixups() {
		t.Fatal("fixup retirement unavailable")
	}
	b.ReclaimStagingFixups(len(want))
	if got := b.Bytes(); !bytes.Equal(got, want) {
		t.Fatal("retiring pages changed image bytes")
	}
	// A pending tail is flushed automatically when mapping ownership transfers.
	tail := []byte{11, 22, 33}
	if err := b.AppendStreamed(tail); err != nil {
		t.Fatal(err)
	}
	want = append(want, tail...)
	file, err := b.DuplicateStagingFile()
	if err != nil || file == nil {
		t.Fatalf("duplicate staging: %v", err)
	}
	defer file.Close()
	mem, _, err := b.Take()
	if err != nil {
		t.Fatal(err)
	}
	defer munmap(mem)
	if !bytes.Equal(mem[:len(want)], want) {
		t.Fatal("transferred image differs from staged data")
	}
	readback := make([]byte, len(want))
	if _, err := file.ReadAt(readback, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readback, want) {
		t.Fatal("file activation missed a relocation")
	}
}

func TestDarwinStreamingWriteFailureFallsBack(t *testing.T) {
	b, err := NewDeferredCompilerCodeBuffer(9<<20, 9<<20, 32, true)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if !b.StreamingStaging() {
		t.Skip("file-backed staging is unavailable")
	}
	first := bytes.Repeat([]byte{0x19}, 200<<10)
	second := bytes.Repeat([]byte{0x83}, 100<<10)
	if err := b.AppendStreamed(first); err != nil {
		t.Fatal(err)
	}
	// The next append must flush the pending first chunk and encounter failure.
	if err := b.file.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendStreamed(second); err != nil {
		t.Fatal(err)
	}
	if b.StreamingStaging() || !b.heap {
		t.Fatal("failed staging did not fall back to heap")
	}
	want := append(bytes.Clone(first), second...)
	if !bytes.Equal(b.Bytes(), want) {
		t.Fatal("fallback changed emitted bytes")
	}
}
