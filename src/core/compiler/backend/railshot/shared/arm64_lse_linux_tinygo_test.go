//go:build arm64 && linux && tinygo

package shared

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestTinyGoLSEReadsARM64Auxv(t *testing.T) {
	for _, tc := range []struct {
		words []uint64
		want  bool
	}{
		{[]uint64{6, 4096, 16, 1 << 8, 0, 0}, true},
		{[]uint64{6, 4096, 16, 1 << 9, 0, 0}, false},
		{[]uint64{6, 4096, 0, 0, 16, 1 << 8}, false},
		{[]uint64{16}, false},
	} {
		var data []byte
		for _, word := range tc.words {
			data = binary.LittleEndian.AppendUint64(data, word)
		}
		if got := arm64AuxvSupportsLSE(bytes.NewReader(data)); got != tc.want {
			t.Fatalf("auxv %v: LSE=%t, want %t", tc.words, got, tc.want)
		}
	}
}
