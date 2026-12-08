package sha256lite

import (
	"crypto/sha256"
	"testing"
)

func TestMatchesStdlib(t *testing.T) {
	inputs := [][]byte{
		nil,
		[]byte(""),
		[]byte("abc"),
		[]byte("abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq"),
		make([]byte, 55),
		make([]byte, 56),
		make([]byte, 64),
		make([]byte, 1024),
	}
	for i := range inputs[len(inputs)-1] {
		inputs[len(inputs)-1][i] = byte(i*31 + 7)
	}
	for i, in := range inputs {
		got := Sum256(in)
		want := sha256.Sum256(in)
		if got != want {
			t.Fatalf("case %d: Sum256 mismatch: got %x want %x", i, got, want)
		}
		h := New()
		for off := 0; off < len(in); off += 13 {
			end := off + 13
			if end > len(in) {
				end = len(in)
			}
			_, _ = h.Write(in[off:end])
		}
		if sum := h.Sum(nil); string(sum) != string(want[:]) {
			t.Fatalf("case %d: streaming mismatch: got %x want %x", i, sum, want)
		}
	}
}
