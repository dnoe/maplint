package ir

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDecodeJSONBOMAndOrderIndependentEqual(t *testing.T) {
	bomPayload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"b":2,"a":1,"nested":{"y":"hi","x":1.50}}`)...)
	v1, err := DecodeJSON(bomPayload)
	if err != nil {
		t.Fatalf("DecodeJSON with BOM failed: %v", err)
	}
	v2, err := DecodeJSON([]byte(`{"a":1,"nested":{"x":1.5,"y":"hi"},"b":2}`))
	if err != nil {
		t.Fatalf("DecodeJSON v2 failed: %v", err)
	}
	if !Equal(v1, v2) {
		t.Fatalf("expected order-independent ir.Equal to return true")
	}

	v3, _ := DecodeJSON([]byte(`{"a":1,"nested":{"x":1.5,"y":"bye"},"b":2}`))
	if Equal(v1, v3) {
		t.Fatalf("expected ir.Equal to return false when nested value differs")
	}
}

func TestDecodeJSONRejectsDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		key  string
	}{
		{"top_level", `{"a":1,"a":2}`, "a"},
		{"nested", `{"outer":{"x":1,"y":2,"x":3}}`, "x"},
		{"in_array", `[{"k":"v","k":"w"}]`, "k"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeJSON([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected duplicate key error for %s", tc.raw)
			}
			if !errors.Is(err, ErrInvalidJSON) {
				t.Fatalf("expected ErrInvalidJSON, got %v", err)
			}
			if !strings.Contains(err.Error(), "duplicate object key") || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("unexpected error message: %v", err)
			}
		})
	}
}

func TestEncodeJSONStringParity(t *testing.T) {
	samples := []string{
		"",
		"hello world",
		`quote " and backslash \ and slash /`,
		"controls:\x00\x08\x0c\n\r\t\x1f\x7f",
		"<script>&amp;</script>",
		"unicode:\u2028\u2029😀",
	}
	for _, s := range samples {
		got, err := EncodeJSON(String(s), false)
		if err != nil {
			t.Fatalf("EncodeJSON(%q): %v", s, err)
		}
		var tmp bytes.Buffer
		enc := json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(s); err != nil {
			t.Fatalf("std Encode(%q): %v", s, err)
		}
		want := bytes.TrimSuffix(tmp.Bytes(), []byte("\n"))
		if !bytes.Equal(got, want) {
			t.Fatalf("string encoding mismatch for %q:\n got:  %s\n want: %s", s, got, want)
		}
		if !utf8.Valid(got) {
			t.Fatalf("output not valid UTF-8: %s", got)
		}
	}
	badGot, err := EncodeJSON(String("badutf8:\xff\xfe"), false)
	if err != nil {
		t.Fatalf("EncodeJSON(badutf8): %v", err)
	}
	if string(badGot) != `"badutf8:\ufffd\ufffd"` {
		t.Fatalf("badutf8 encoding = %s, want %q", badGot, `"badutf8:\ufffd\ufffd"`)
	}
}

func TestWriteJSONStringZeroAlloc(t *testing.T) {
	var buf bytes.Buffer
	buf.Grow(4096)
	allocs := testing.AllocsPerRun(100, func() {
		buf.Reset()
		writeJSONString(&buf, `Acme "Supply" <Co> & line\nbreak`)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs in writeJSONString, got %v", allocs)
	}
}

func BenchmarkWriteJSONString(b *testing.B) {
	var buf bytes.Buffer
	buf.Grow(4096)
	s := `Acme "Supply" <Co> & line\nbreak`
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		buf.Reset()
		writeJSONString(&buf, s)
	}
}

func BenchmarkEncodeJSON(b *testing.B) {
	doc, err := DecodeJSON([]byte(`{
		"order_id": "PO-10442",
		"customer": "Acme <Logistics> & \"Supply\"",
		"currency": "USD",
		"total": "1234.56",
		"lines": [
			{"sku": "SKU-001", "qty": 3, "price": "19.99", "note": "line1\nfast"},
			{"sku": "SKU-002", "qty": 10, "price": "117.46", "note": "standard"}
		]
	}`))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := EncodeJSON(doc, false)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) == 0 {
			b.Fatal("empty")
		}
	}
}
