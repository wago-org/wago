//go:build linux && arm64

package runtime

import (
	"syscall"
	"testing"
	"unsafe"
)

func TestReclaimSparseLinearPagesPreservesZeroOnReuse(t *testing.T) {
	const page = 4096
	if syscall.Getpagesize() != page {
		t.Skip("requires 4 KiB base pages")
	}
	j, err := NewJobMemory(arm64PMDPageBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, i := range []int{0, page, 15*page + 19, 144 * page, len(j.mem) - 1} {
		j.mem[i] = 0x7f
	}
	if !reclaimSparseLinearPages(j.mem, arm64PMDPageBytes) {
		t.Fatal("private sparse mapping was not eligible")
	}
	for i, b := range j.mem {
		if b != 0 {
			t.Fatalf("byte %d remained dirty", i)
		}
	}
	for i := 0; i < 32*page; i += page {
		j.mem[i] = 0x47
	}
	if reclaimSparseLinearPages(j.mem, arm64PMDPageBytes) || j.mem[0] != 0x47 {
		t.Fatal("dense mapping did not defer to the ordinary discard")
	}
}

func TestReleaseSparseSmallLinearMemoryDoesNotPopulatePages(t *testing.T) {
	const memoryBytes = 5 * 65536
	if syscall.Getpagesize() != pageSize {
		t.Skip("requires 4 KiB base pages")
	}
	j, err := NewJobMemoryGrowable(memoryBytes, memoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	j.LinearMemory()[7*pageSize] = 0xa5
	if err := j.reclaimForReuse(0, 0); err != nil {
		t.Fatal(err)
	}
	used := roundUpPage(basedataSize + memoryBytes)
	var resident [(basedataSize + memoryBytes + pageSize - 1) / pageSize]byte
	_, _, errno := syscall.Syscall(syscall.SYS_MINCORE,
		uintptr(unsafe.Pointer(unsafe.SliceData(j.mem))), uintptr(used),
		uintptr(unsafe.Pointer(&resident[0])))
	if errno != 0 {
		t.Fatal(errno)
	}
	dirty := (basedataSize + 7*pageSize) / pageSize
	for page, state := range resident {
		wantResident := page == 0 || page == dirty
		if (state&1 != 0) != wantResident {
			t.Fatalf("mapping page %d resident = %t, want %t", page, state&1 != 0, wantResident)
		}
	}
	if got := j.LinearMemory()[7*pageSize]; got != 0 {
		t.Fatalf("dirty byte after reclaim = %#x, want 0", got)
	}
}

func TestReleaseTwoPageLinearMemoryKeepsPagesWarm(t *testing.T) {
	const memoryBytes = 2 * 65536
	if syscall.Getpagesize() != pageSize {
		t.Skip("requires 4 KiB base pages")
	}
	j, err := NewJobMemoryGrowable(memoryBytes, memoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	j.LinearMemory()[7*pageSize] = 0xa5

	if err := j.reclaimForReuse(0, 0); err != nil {
		t.Fatal(err)
	}

	used := roundUpPage(basedataSize + memoryBytes)
	var resident [(basedataSize + memoryBytes + pageSize - 1) / pageSize]byte
	if !linearPageResidency(j.mem[:used], resident[:]) {
		t.Fatal("mincore failed")
	}
	for page, state := range resident {
		if state&1 == 0 {
			t.Fatalf("mapping page %d became cold", page)
		}
	}
	if got := j.LinearMemory()[7*pageSize]; got != 0 {
		t.Fatalf("dirty byte after reclaim = %#x, want 0", got)
	}
}
