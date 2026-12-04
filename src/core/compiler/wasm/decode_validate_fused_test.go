package wasm

import "testing"

func TestFusedDecodeBorrowsCustomSectionPayload(t *testing.T) {
	data := []byte("\x00asm\x01\x00\x00\x00\x00\x05\x01xabc")
	borrowed, err := DecodeModuleForValidationWithFeatures(data, ValidationFeatures{})
	if err != nil {
		t.Fatal(err)
	}
	owned, err := DecodeModule(data)
	if err != nil {
		t.Fatal(err)
	}
	view := borrowed.Customs[0].Data
	ownedPayload := owned.Customs[0].Data
	if string(view) != "abc" || cap(view) != len(view) || &view[0] != &data[len(data)-3] {
		t.Fatalf("compiler payload = %q (capacity %d)", view, cap(view))
	}
	if string(ownedPayload) != "abc" || &ownedPayload[0] == &view[0] {
		t.Fatalf("standalone decoder did not own its payload: %q", ownedPayload)
	}
}

func fusedDecodeValidateForTest(data []byte, features ValidationFeatures) error {
	m, err := DecodeModuleForValidationWithFeatures(data, features)
	if err != nil {
		return err
	}
	return ValidateModuleWithFeatures(m, features)
}
func TestFusedDecodeValidateParity(t *testing.T) {
	features := ValidationFeatures{MultiMemory: true}
	for kind := uint8(0); kind < 7; kind++ {
		for _, funcs := range []uint8{1, 8, 32} {
			for mutation := uint8(0); mutation < 5; mutation++ {
				for _, arg := range []uint32{0, 5, 17, 23, 222} {
					data := mutateDifferentialModule(generatedDifferentialModule(kind, funcs), mutation, arg)
					want := byteBackedDecodeThenValidateWithFeatures(data, features)
					_, linkErr := DecodeModuleForLinkValidation(data, features)
					if (want == nil) != (linkErr == nil) {
						t.Fatalf("kind=%d funcs=%d mutation=%d arg=%d: separate=%v link=%v", kind, funcs, mutation, arg, want, linkErr)
					}
					got := fusedDecodeValidateForTest(data, features)
					if (want == nil) != (got == nil) {
						t.Fatalf("kind=%d funcs=%d mutation=%d arg=%d: separate=%v fused=%v", kind, funcs, mutation, arg, want, got)
					}
				}
			}
		}
	}
}
func TestDecodeModuleForLinkValidationDiscardsRawCustomPayload(t *testing.T) {
	data := []byte{'\x00', 'a', 's', 'm', 1, 0, 0, 0, 0, 5, 1, 'x', 0x10, 0x20, 0x30}
	module, err := DecodeModuleForLinkValidation(data, ValidationFeatures{})
	if err != nil || len(module.Customs) != 0 {
		t.Fatalf("link validation retained the custom section or failed: %v", err)
	}
	full, err := DecodeModule(data)
	if err != nil || len(full.Customs) != 1 || len(full.Customs[0].Data) != 3 {
		t.Fatalf("ordinary decoding did not retain the custom section: %v", err)
	}
}

func TestCompilerDecodeBorrowsCustomPayload(t *testing.T) {
	source := module(section(secCustom, 1, 'x', 0x10, 0x20))
	var scratch CompilerDecodeScratch
	compiler, err := scratch.DecodeForValidation(source, ValidationFeatures{})
	if err != nil {
		t.Fatal(err)
	}
	owned, err := DecodeModuleByteBackedWithFeatures(source, ValidationFeatures{})
	if err != nil {
		t.Fatal(err)
	}
	got := compiler.Customs[0].Data
	if len(got) != 2 || cap(got) != 2 || &got[0] != &source[len(source)-2] {
		t.Fatalf("compiler custom payload is not the bounded source view: %x", got)
	}
	if &owned.Module.Customs[0].Data[0] == &got[0] || owned.Module.Customs[0].Data[1] != 0x20 {
		t.Fatal("standalone byte-backed decoder did not preserve owned custom data")
	}
}

func FuzzFusedDecodeValidate(f *testing.F) {
	for kind := uint8(0); kind < 7; kind++ {
		f.Add(generatedDifferentialModule(kind, 1))
	}
	f.Add([]byte("\x00asm\x01\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		features := ValidationFeatures{MultiMemory: true}
		want := byteBackedDecodeThenValidateWithFeatures(data, features)
		got := fusedDecodeValidateForTest(data, features)
		if (want == nil) != (got == nil) {
			t.Fatalf("separate=%v fused=%v", want, got)
		}
	})
}

func FuzzFusedDecodeValidateGenerated(f *testing.F) {
	for kind := uint8(0); kind < 7; kind++ {
		f.Add(kind, uint8(8), uint8(0), uint32(0))
	}
	f.Fuzz(func(t *testing.T, kind, funcs, mutation uint8, arg uint32) {
		data := mutateDifferentialModule(generatedDifferentialModule(kind, funcs), mutation, arg)
		features := ValidationFeatures{MultiMemory: true}
		want := byteBackedDecodeThenValidateWithFeatures(data, features)
		got := fusedDecodeValidateForTest(data, features)
		if (want == nil) != (got == nil) {
			t.Fatalf("separate=%v fused=%v", want, got)
		}
	})
}
