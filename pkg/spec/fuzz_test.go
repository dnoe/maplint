package spec

import (
	"bytes"
	"encoding/json"
	"testing"
)

func FuzzSpecNormalizeToJSON(f *testing.F) {
	f.Add([]byte(`{"rules":[{"id":"r1","outputs":[{"id":"o1","format":"json","template":{"a":1}}]}]}`))
	f.Add([]byte("// comment\n{\n  # hash comment\n  \"a\": 1,\n  \"b\": [1, 2,],\n}\n"))
	f.Add([]byte("maps:\n  uom:\n    EA: EACH\nrules:\n  - id: r1\n    stop: true\n    outputs:\n      - id: o1\n        format: json\n        template:\n          ok: true\n"))
	f.Add([]byte("   \xef\xbb\xbf  "))

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64*1024 {
			return
		}
		out1, err1 := NormalizeToJSON(raw)
		out2, err2 := NormalizeToJSON(raw)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("non-deterministic NormalizeToJSON error: %v vs %v", err1, err2)
		}
		if err1 != nil {
			return
		}
		if !bytes.Equal(out1, out2) {
			t.Fatalf("non-deterministic NormalizeToJSON output")
		}
		if !json.Valid(out1) {
			t.Fatalf("NormalizeToJSON produced invalid JSON: %s", out1)
		}
	})
}
