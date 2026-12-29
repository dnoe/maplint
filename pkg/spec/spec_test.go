package spec

import (
	"errors"
	"strings"
	"testing"
)

func TestRejectDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "strict_json",
			raw:  `{"a": 1, "a": 2}`,
			want: `duplicate object key "a"`,
		},
		{
			name: "jsonc_with_trailing_comma",
			raw:  "{\n  // comment\n  \"a\": 1,\n  \"a\": 2,\n}",
			want: `duplicate object key "a"`,
		},
		{
			name: "yaml_map",
			raw:  "maps:\n  uom:\n    EA: EACH\n    EA: UNIT\n",
			want: `duplicate key "EA" in YAML map at line 4`,
		},
		{
			name: "yaml_flow_map",
			raw:  "x: {a: 1, b: 2, a: 3}\n",
			want: `duplicate key "a" in YAML flow map at line 1`,
		},
		{
			name: "yaml_embedded_json_compact",
			raw:  "x: {\"a\":1,\"a\":2}\n",
			want: `duplicate key "a" in YAML flow map at line 1`,
		},
		{
			name: "yaml_embedded_json_nested",
			raw:  "x: {outer: {\"k\": 1, /* c */ \"k\": 2,}}\n",
			want: `duplicate key "k" in YAML flow map at line 1`,
		},
		{
			name: "yaml_embedded_json_in_seq",
			raw:  "items:\n  - [{\"id\": 1, \"id\": 2}]\n",
			want: `duplicate key "id" in YAML flow map at line 2`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeToJSON([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error for %s", tc.raw)
			}
			if !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("expected ErrInvalidSpec, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestYAMLFlowSingleQuotedCommentMarkers(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "single_quoted_slash_star",
			raw:  "rules:\n  - {id: 'a', note: '/* literal'}\n",
			want: `{"rules":[{"id":"a","note":"/* literal"}]}`,
		},
		{
			name: "single_quoted_hash",
			raw:  "items:\n  - {id: 'a', color: '#fff'}\n",
			want: `{"items":[{"id":"a","color":"#fff"}]}`,
		},
		{
			name: "single_quoted_escaped_apostrophe_and_comment",
			raw:  "x: {msg: 'it''s /* literal # hash'}\n",
			want: `{"x":{"msg":"it's /* literal # hash"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeToJSON([]byte(tc.raw))
			if err != nil {
				t.Fatalf("NormalizeToJSON(%q) failed: %v", tc.raw, err)
			}
			if string(got) != tc.want {
				t.Fatalf("NormalizeToJSON(%q) = %s, want %s", tc.raw, string(got), tc.want)
			}
		})
	}
}
