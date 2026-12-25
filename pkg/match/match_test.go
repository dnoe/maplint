package match

import (
	"testing"

	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
)

func TestMissingAndNullSemantics(t *testing.T) {
	mustExpr := func(raw string) *CompiledExpr {
		t.Helper()
		v, err := ir.DecodeJSON([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeJSON(%s): %v", raw, err)
		}
		e, err := Compile(v)
		if err != nil {
			t.Fatalf("Compile(%s): %v", raw, err)
		}
		return e
	}
	mustDoc := func(raw string) jsonpath.Scope {
		t.Helper()
		v, err := ir.DecodeJSON([]byte(raw))
		if err != nil {
			t.Fatalf("DecodeJSON(%s): %v", raw, err)
		}
		return jsonpath.Scope{Current: v, Root: v}
	}

	missingDoc := mustDoc(`{}`)
	nullDoc := mustDoc(`{"status": null}`)
	valDoc := mustDoc(`{"status": "open"}`)

	cases := []struct {
		name string
		expr string
		doc  jsonpath.Scope
		want bool
	}{
		// Missing scalar field (!exists)
		{"missing_eq", `{"path":"$.status","op":"eq","value":"open"}`, missingDoc, false},
		{"missing_neq", `{"path":"$.status","op":"neq","value":"open"}`, missingDoc, false},
		{"missing_in", `{"path":"$.status","op":"in","values":["open","closed"]}`, missingDoc, false},
		{"missing_nin", `{"path":"$.status","op":"nin","values":["open","closed"]}`, missingDoc, false},
		{"missing_exists", `{"path":"$.status","op":"exists"}`, missingDoc, false},
		{"missing_not_exists", `{"path":"$.status","op":"not_exists"}`, missingDoc, true},
		{"missing_is_null", `{"path":"$.status","op":"is_null"}`, missingDoc, false},
		{"missing_not_null", `{"path":"$.status","op":"not_null"}`, missingDoc, false},
		{"missing_eq_null", `{"path":"$.status","op":"eq","value":null}`, missingDoc, false},
		{"missing_neq_null", `{"path":"$.status","op":"neq","value":null}`, missingDoc, false},
		{"missing_nin_null", `{"path":"$.status","op":"nin","values":[null]}`, missingDoc, false},

		// Explicit null scalar field (exists == true, KindNull)
		{"null_eq_str", `{"path":"$.status","op":"eq","value":"open"}`, nullDoc, false},
		{"null_neq_str", `{"path":"$.status","op":"neq","value":"open"}`, nullDoc, true},
		{"null_eq_null", `{"path":"$.status","op":"eq","value":null}`, nullDoc, true},
		{"null_neq_null", `{"path":"$.status","op":"neq","value":null}`, nullDoc, false},
		{"null_in_str", `{"path":"$.status","op":"in","values":["open","closed"]}`, nullDoc, false},
		{"null_in_with_null", `{"path":"$.status","op":"in","values":["open",null]}`, nullDoc, true},
		{"null_nin_str", `{"path":"$.status","op":"nin","values":["open","closed"]}`, nullDoc, true},
		{"null_nin_with_null", `{"path":"$.status","op":"nin","values":["open",null]}`, nullDoc, false},
		{"null_exists", `{"path":"$.status","op":"exists"}`, nullDoc, true},
		{"null_not_exists", `{"path":"$.status","op":"not_exists"}`, nullDoc, false},
		{"null_is_null", `{"path":"$.status","op":"is_null"}`, nullDoc, true},
		{"null_not_null", `{"path":"$.status","op":"not_null"}`, nullDoc, false},

		// Present non-null scalar field
		{"val_eq", `{"path":"$.status","op":"eq","value":"open"}`, valDoc, true},
		{"val_neq", `{"path":"$.status","op":"neq","value":"open"}`, valDoc, false},
		{"val_in", `{"path":"$.status","op":"in","values":["open","closed"]}`, valDoc, true},
		{"val_nin", `{"path":"$.status","op":"nin","values":["closed","hold"]}`, valDoc, true},
		{"val_exists", `{"path":"$.status","op":"exists"}`, valDoc, true},
		{"val_not_exists", `{"path":"$.status","op":"not_exists"}`, valDoc, false},
		{"val_is_null", `{"path":"$.status","op":"is_null"}`, valDoc, false},
		{"val_not_null", `{"path":"$.status","op":"not_null"}`, valDoc, true},

		// Wildcard missing / empty array parity with scalar !exists
		{"wc_missing_eq", `{"path":"$.items[*].status","op":"eq","value":"open"}`, missingDoc, false},
		{"wc_missing_neq", `{"path":"$.items[*].status","op":"neq","value":"open"}`, missingDoc, false},
		{"wc_missing_in", `{"path":"$.items[*].status","op":"in","values":["open"]}`, missingDoc, false},
		{"wc_missing_nin", `{"path":"$.items[*].status","op":"nin","values":["open"]}`, missingDoc, false},
		{"wc_missing_exists", `{"path":"$.items[*].status","op":"exists"}`, missingDoc, false},
		{"wc_missing_not_exists", `{"path":"$.items[*].status","op":"not_exists"}`, missingDoc, true},
		{"wc_missing_is_null", `{"path":"$.items[*].status","op":"is_null"}`, missingDoc, false},
		{"wc_missing_not_null", `{"path":"$.items[*].status","op":"not_null"}`, missingDoc, false},

		{"wc_empty_neq", `{"path":"$.items[*].status","op":"neq","value":"open"}`, mustDoc(`{"items":[]}`), false},
		{"wc_empty_nin", `{"path":"$.items[*].status","op":"nin","values":["open"]}`, mustDoc(`{"items":[]}`), false},
		{"wc_empty_exists", `{"path":"$.items[*].status","op":"exists"}`, mustDoc(`{"items":[]}`), false},
		{"wc_empty_not_exists", `{"path":"$.items[*].status","op":"not_exists"}`, mustDoc(`{"items":[]}`), true},

		// Wildcard with explicit null item
		{"wc_null_is_null", `{"path":"$.items[*].status","op":"is_null"}`, mustDoc(`{"items":[{"status":null}]}`), true},
		{"wc_null_not_null", `{"path":"$.items[*].status","op":"not_null"}`, mustDoc(`{"items":[{"status":null}]}`), false},
		{"wc_null_neq_str", `{"path":"$.items[*].status","op":"neq","value":"open"}`, mustDoc(`{"items":[{"status":null}]}`), true},
		{"wc_null_nin_str", `{"path":"$.items[*].status","op":"nin","values":["open"]}`, mustDoc(`{"items":[{"status":null}]}`), true},
		{"wc_null_nin_null", `{"path":"$.items[*].status","op":"nin","values":[null]}`, mustDoc(`{"items":[{"status":null}]}`), false},
		{"wc_mixed_neq_all", `{"path":"$.items[*].status","op":"neq","value":"open"}`, mustDoc(`{"items":[{"status":"closed"},{"status":"open"}]}`), false},
		{"wc_mixed_neq_pass", `{"path":"$.items[*].status","op":"neq","value":"open"}`, mustDoc(`{"items":[{"status":"closed"},{"status":"hold"}]}`), true},
		{"wc_mixed_nin_all", `{"path":"$.items[*].status","op":"nin","values":["open","bad"]}`, mustDoc(`{"items":[{"status":"closed"},{"status":"bad"}]}`), false},
		{"wc_mixed_nin_pass", `{"path":"$.items[*].status","op":"nin","values":["open","bad"]}`, mustDoc(`{"items":[{"status":"closed"},{"status":"hold"}]}`), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mustExpr(tc.expr).Eval(tc.doc)
			if got != tc.want {
				t.Fatalf("%s: Eval(%s) = %v, want %v", tc.name, tc.expr, got, tc.want)
			}
		})
	}
}
