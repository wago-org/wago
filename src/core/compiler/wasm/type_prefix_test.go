package wasm

import "testing"

func TestDecodeRecTypePrefix(t *testing.T) {
	data := []byte{0x60, 0x01, 0x7f, 0x01, 0x7e, 0xff}
	typeDef, n, err := DecodeRecTypePrefix(data)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(data)-1 || len(typeDef.SubTypes) != 1 {
		t.Fatalf("decoded %#v in %d bytes", typeDef, n)
	}
	fn := typeDef.SubTypes[0].Comp
	if fn.Kind != CompFunc || len(fn.Params) != 1 || fn.Params[0] != I32 || len(fn.Results) != 1 || fn.Results[0] != I64 {
		t.Fatalf("function type = %#v", fn)
	}
}

func TestDecodeExternTypePrefix(t *testing.T) {
	typeDef, n, err := DecodeExternTypePrefix([]byte{0x03, 0x7f, 0x00, 0xff})
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || typeDef.Kind != ExternGlobal || typeDef.GlobalType() != (GlobalType{Type: I32}) {
		t.Fatalf("external type = %#v in %d bytes", typeDef, n)
	}
}
