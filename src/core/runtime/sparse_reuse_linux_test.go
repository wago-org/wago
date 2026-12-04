//go:build linux && (amd64 || arm64 || riscv64)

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
	j, err := NewJobMemory(linuxPMDPageBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, i := range []int{0, page, 15*page + 19, 144 * page, len(j.mem) - 1} {
		j.mem[i] = 0x7f
	}
	if !reclaimSparseLinearPages(j.mem, linuxPMDPageBytes) {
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
	if reclaimSparseLinearPages(j.mem, linuxPMDPageBytes) || j.mem[0] != 0x47 {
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

func TestReleaseGrownLinearMemoryRetainsOnlyBoundedTail(t *testing.T) {
	if syscall.Getpagesize() != pageSize {
		t.Skip("requires 4 KiB base pages")
	}
	const logical = 19 * 65536
	const page = 4096
	j, err := NewJobMemory(logical)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for p := range 5 {
		j.mem[p*page+19] = 0xa7
	}
	const tail = 268
	for p := tail; p < tail+14; p++ {
		j.mem[p*page+19] = 0x59
	}
	if err := j.reclaimForReuse(0, 0); err != nil {
		t.Fatal(err)
	}
	used := roundUpPage(basedataSize + logical)
	resident := make([]byte, used/page)
	if !linearPageResidency(j.mem[:used], resident) {
		t.Fatal("mincore failed")
	}
	for p, state := range resident {
		want := (p == 3 || p == 4 || p >= tail && p < tail+14)
		if (state&1 != 0) != want {
			t.Fatalf("page %d resident = %t, want %t", p, state&1 != 0, want)
		}
	}
	for p, b := range j.mem[:used] {
		if b != 0 {
			t.Fatalf("byte %d remained dirty: %#x", p, b)
		}
	}
}

func TestReleaseAfterSmallerReuseDropsThePreviousTail(t *testing.T) {
	if syscall.Getpagesize() != pageSize {
		t.Skip("requires 4 KiB base pages")
	}
	const previous = 19 * 65536
	const next = 4 * 65536
	j, err := NewJobMemory(previous)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	const offset = 270*4096 + 19
	j.mem[offset] = 0xd7
	if err := j.reclaimForReuse(0, 0); err != nil {
		t.Fatal(err)
	}
	page := j.mem[offset&^4095 : (offset&^4095)+4096]
	var present [1]byte
	if !linearPageResidency(page, present[:]) || present[0]&1 == 0 {
		t.Fatal("tail was not retained before reuse")
	}
	j.reset(next, previous, j.linLen, false)
	if err := j.reclaimForReuse(0, 0); err != nil {
		t.Fatal(err)
	}
	if !linearPageResidency(page, present[:]) || present[0]&1 != 0 {
		t.Fatal("tail from a larger reservation remained resident")
	}
	if j.mem[offset] != 0 {
		t.Fatal("released tail was not zero")
	}
}
