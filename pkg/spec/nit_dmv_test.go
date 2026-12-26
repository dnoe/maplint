package spec

import (
	"errors"
	"strings"
	"testing"
)

func TestUnterminatedBlockCommentAndYAMLQuoteComment(t *testing.T) {
	// Unterminated /* block comment must return ErrInvalidSpec.
	for _, src := range []string{
		`/* unclosed comment`,
		`{"a": 1 /* unclosed}`,
	} {
		_, err := NormalizeToJSON([]byte(src))
		if !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("NormalizeToJSON(%q): expected ErrInvalidSpec, got %v", src, err)
		}
	}

	// Unquoted apostrophe before inline # comment must not swallow comment.
	yamlDoc := "label: vendor's order # trailing comment\n"
	got, err := NormalizeToJSON([]byte(yamlDoc))
	if err != nil {
		t.Fatalf("NormalizeToJSON(%q) failed: %v", yamlDoc, err)
	}
	if string(got) != `{"label":"vendor's order"}` {
		t.Fatalf("unexpected JSON: %s", string(got))
	}
	// Escaped '' inside single-quoted YAML literal must preserve quote context.
	if s := stripYAMLInlineComment(`note: 'it''s # not a comment' # real comment`); !strings.HasSuffix(s, `'it''s # not a comment'`) {
		t.Fatalf("unexpected stripYAMLInlineComment result: %q", s)
	}

	// Valid YAML values containing "/*" must NOT fail as unterminated JSONC block comments.
	for _, y := range []struct {
		in   string
		want string
	}{
		{"path: /var/log/*\n", `{"path":"/var/log/*"}`},
		{"accept: application/* # glob header\n", `{"accept":"application/*"}`},
	} {
		gotY, err := NormalizeToJSON([]byte(y.in))
		if err != nil {
			t.Fatalf("NormalizeToJSON(%q) unexpected error: %v", y.in, err)
		}
		if string(gotY) != y.want {
			t.Fatalf("NormalizeToJSON(%q) = %s, want %s", y.in, string(gotY), y.want)
		}
	}
}
