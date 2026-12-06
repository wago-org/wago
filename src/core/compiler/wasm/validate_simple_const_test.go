package wasm

import "testing"

func TestSimpleNumericConstExpr(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		typ  ValType
		ok   bool
	}{
		{"i32", []byte{0x41, 0x7f, 0x0b}, I32, true},
		{"i32-long", []byte{0x41, 0xd2, 0x00, 0x0b}, I32, true},
		{"i64", []byte{0x42, 0x80, 0x01, 0x0b}, I64, true},
		{"f32", []byte{0x43, 0, 0, 0xc0, 0x7f, 0x0b}, F32, true},
		{"f64", []byte{0x44, 0, 0, 0, 0, 0, 0, 0, 0, 0x0b}, F64, true},
		{"extended", []byte{0x41, 0, 0x41, 1, 0x6a, 0x0b}, ValType{}, false},
		{"reference", []byte{0xd2, 0, 0x0b}, ValType{}, false},
		{"trailing", []byte{0x41, 0, 0x0b, 0}, ValType{}, false},
		{"missing-end", []byte{0x41, 0, 0}, ValType{}, false},
		{"bad-i32-leb", []byte{0x41, 0x80, 0x80, 0x80, 0x80, 0x10, 0x0b}, ValType{}, false},
		{"truncated-float", []byte{0x43, 0, 0, 0x0b}, ValType{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typ, ok := simpleNumericConstExpr(tc.body)
			if ok != tc.ok || ok && typ != tc.typ {
				t.Fatalf("got (%v, %t), want (%v, %t)", typ, ok, tc.typ, tc.ok)
			}
		})
	}
}
