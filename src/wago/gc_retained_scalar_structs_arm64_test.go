//go:build (darwin || linux) && arm64 && !tinygo

package wago

import (
	_ "embed"
	"math"
	"slices"
	"testing"
)

//go:embed testdata/gc_retained_scalar_structs.wasm
var retainedScalarStructsModule []byte

func TestGCNativeRetainedScalarStructs(t *testing.T) {
	compiled, err := Compile(NewRuntimeConfig().WithCoreFeatures(CoreFeaturesV3), retainedScalarStructsModule)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	for _, test := range []struct {
		name string
		cfg  GCConfig
	}{
		{"throughput", GCConfig{}},
		{"collect-every-allocation", GCConfig{CollectEveryAlloc: true, StressNurseryBytes: 512, VerifyAfterCollect: true}},
		{"tiny", GCConfig{Profile: GCProfileTiny, TinyHeapBytes: 1 << 20, TinyBlockBytes: 16, TinyCollectEveryAlloc: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			instance, err := Instantiate(compiled, InstantiateOptions{GC: test.cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer instance.Close()
			testGCArrayCopyLoop(t, instance)
			var weightedSum uint32
			for i := range int32(37) {
				weightedSum += uint32(-987654321 * (123456789 - 17*i))
			}
			values, err := instance.Invoke("weighted-sum", 40)
			if err != nil || !slices.Equal(values, []uint64{uint64(weightedSum)}) {
				t.Fatalf("weighted-sum(40) = %v, %v, want %#x", values, err, weightedSum)
			}
			if _, err := instance.Invoke("weighted-sum", 36); err == nil {
				t.Fatal("weighted-sum accepted an array that was too short")
			}
			if _, err := instance.Invoke("weighted-sum-null"); err == nil {
				t.Fatal("weighted-sum accepted a null array")
			}
			for _, check := range []struct {
				dst, src, count, want uint64
			}{
				{1, 0, 3, 0x3211}, {0, 1, 3, 0x4432}, {4, 4, 0, 0x4321},
			} {
				values, err := instance.Invoke("copy-overlap", check.dst, check.src, check.count)
				if err != nil || !slices.Equal(values, []uint64{check.want}) {
					t.Fatalf("copy-overlap(%d, %d, %d) = %v, %v, want %#x",
						check.dst, check.src, check.count, values, err, check.want)
				}
			}
			if _, err := instance.Invoke("copy-overlap", 5, 4, 0); err == nil {
				t.Fatal("zero-length copy accepted an out-of-range destination")
			}
			for _, offsets := range [][3]int{{1, 0, 26}, {0, 1, 26}, {4, 8, 24}, {10, 10, 15}} {
				dst, src, count := offsets[0], offsets[1], offsets[2]
				var data [37]uint32
				for i := range data {
					data[i] = uint32(i)
				}
				copy(data[dst:dst+count], data[src:src+count])
				var checksum uint32
				for _, value := range data {
					checksum = checksum*31 + value
				}
				values, err := instance.Invoke("copy-vector", uint64(dst), uint64(src), uint64(count))
				if err != nil || !slices.Equal(values, []uint64{uint64(checksum)}) {
					t.Fatalf("copy-vector%v = %v, %v, want %#x", offsets, values, err, checksum)
				}
			}
			const count = 64
			for range 3 {
				if _, err := instance.Invoke("fill", count); err != nil {
					t.Fatal(err)
				}
				if err := instance.CollectGC(); err != nil {
					t.Fatal(err)
				}
				for _, index := range []uint64{0, count / 2, count - 1} {
					values, err := instance.Invoke("fields", index)
					want := []uint64{index, 0x1234567890000000 + index, uint64(math.Float32bits(float32(index)))}
					if err != nil || !slices.Equal(values, want) {
						t.Fatalf("fields(%d) = %v, %v, want %v", index, values, err, want)
					}
				}
				values, err := instance.Invoke("same", 0, 0)
				if err != nil || !slices.Equal(values, []uint64{1}) {
					t.Fatalf("same(0, 0) = %v, %v", values, err)
				}
				values, err = instance.Invoke("same", 0, count-1)
				if err != nil || !slices.Equal(values, []uint64{0}) {
					t.Fatalf("same(0, %d) = %v, %v", count-1, values, err)
				}
			}
		})
	}
}

func testGCArrayCopyLoop(t *testing.T, in *Instance) {
	t.Helper()
	for _, test := range []struct {
		length, start, first, end, result uint64
	}{
		{40, 0, 0, 37, 37}, {40, 7, 7, 37, 37}, {40, 36, 36, 37, 37},
		{40, 37, 37, 38, 38}, {7, 0, 0, 7, 0}, {40, 0xffffffff, 0, 0, 0},
	} {
		if _, err := in.Invoke("copy-setup", test.length, 40); err != nil {
			t.Fatal(err)
		}
		values, err := in.Invoke("copy-loop", test.start)
		if test.result == 0 && err == nil || test.result != 0 && (err != nil || !slices.Equal(values, []uint64{test.result})) {
			t.Fatalf("copy-loop(length=%d, start=%d) = %v, %v, want %d (0 denotes a trap)", test.length, test.start, values, err, test.result)
		}
		for i := range uint64(40) {
			var want uint64
			if test.first <= i && i < test.end {
				want = 7
			}
			values, err := in.Invoke("copy-result", i)
			if err != nil || !slices.Equal(values, []uint64{want}) {
				t.Fatalf("copy result length=%d start=%d at %d = %v, %v, want %d", test.length, test.start, i, values, err, want)
			}
		}
	}
}
