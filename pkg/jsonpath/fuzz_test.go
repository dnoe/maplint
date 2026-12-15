package jsonpath

import (
	"testing"

	"github.com/dnoe/maplint/pkg/ir"
)

func FuzzJSONPathCompileAndEval(f *testing.F) {
	f.Add("$.items[*].sku", `{"items":[{"sku":"A1"},{"sku":"B2"}],"meta":{"ok":true}}`)
	f.Add("$root.headers['x-hook-id']", `{"headers":{"X-Hook-ID":"123"}}`)
	f.Add("$headers.content-type", `{"a":1}`)
	f.Add("$.arr[0].nested[2]", `{"arr":[{"nested":["x","y","z"]}]}`)
	f.Add("$bad..path", `{}`)

	f.Fuzz(func(t *testing.T, expr string, rawJSON string) {
		if len(expr) > 1024 || len(rawJSON) > 32*1024 {
			return
		}
		cp1, err1 := Compile(expr)
		cp2, err2 := Compile(expr)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("non-deterministic Compile(%q): %v vs %v", expr, err1, err2)
		}
		if err1 != nil {
			return
		}
		if len(cp1.Steps) > MaxSegments {
			t.Fatalf("Compile(%q) exceeded MaxSegments: %d", expr, len(cp1.Steps))
		}

		val, jerr := ir.DecodeJSON([]byte(rawJSON))
		if jerr != nil {
			val = ir.Object([]ir.Field{{Key: "raw", Val: ir.String(rawJSON)}})
		}
		sc := Scope{
			Current: val,
			Root:    val,
			Headers: ir.Object([]ir.Field{{Key: "x-test", Val: ir.String("1")}}),
			Vars:    map[string]ir.Value{"item": val, "item_index": ir.MustInt64(0)},
		}

		v1, ok1 := cp1.EvalSingle(sc)
		v2, ok2 := cp2.EvalSingle(sc)
		if ok1 != ok2 || v1.Kind != v2.Kind {
			t.Fatalf("non-deterministic EvalSingle(%q)", expr)
		}
		all1 := cp1.EvalAll(sc)
		all2 := cp2.EvalAll(sc)
		if len(all1) != len(all2) {
			t.Fatalf("non-deterministic EvalAll(%q)", expr)
		}
		seq1 := cp1.EvalSequence(sc)
		seq2 := cp2.EvalSequence(sc)
		if len(seq1) != len(seq2) {
			t.Fatalf("non-deterministic EvalSequence(%q)", expr)
		}
	})
}
