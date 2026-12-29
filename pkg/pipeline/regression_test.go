package pipeline_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/expr"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
	"github.com/dnoe/maplint/pkg/pipeline"
	"github.com/dnoe/maplint/pkg/render"
)

func TestValidateHeaderNameReservedParity(t *testing.T) {
	blocked := []string{
		"X-X12Hook-Signature",
		"X-JoinHook-Signature",
		"X-Webhook-Idempotency-Key",
		"Expect",
		"Content-Encoding",
		"Accept-Encoding",
	}
	for _, hdr := range blocked {
		spec := `
rules:
  - id: r1
    outputs:
      - id: out1
        mode: primary
        target_url: https://example.com/hook
        format: json
        headers:
          ` + hdr + `: "val"
        template:
          ok: true
`
		_, err := pipeline.Compile([]byte(spec), pipeline.DefaultLimits())
		if !errors.Is(err, pipeline.ErrInvalidProgram) {
			t.Fatalf("expected header %q to be rejected with ErrInvalidProgram, got %v", hdr, err)
		}
	}

	// X-Hook-Dedupe-Key must stay allowed for downstream deduplication.
	allowed := `
rules:
  - id: r1
    outputs:
      - id: out1
        mode: primary
        target_url: https://example.com/hook
        format: json
        headers:
          X-Hook-Dedupe-Key: "${$.id}"
        template:
          ok: true
`
	if _, err := pipeline.Compile([]byte(allowed), pipeline.DefaultLimits()); err != nil {
		t.Fatalf("expected X-Hook-Dedupe-Key to remain allowed, got %v", err)
	}
}

func TestRenderNDJSONRespectsTightMaxBytes(t *testing.T) {
	doc, err := ir.DecodeJSON([]byte(`{"rows":[{"id":"1","v":"aaaaaaaaaa"},{"id":"2","v":"bbbbbbbbbb"}]}`))
	if err != nil {
		t.Fatalf("DecodeJSON: %v", err)
	}
	// Test with nil EvalBudget so we exercise limitedBuffer.remaining() and EncodeJSONBounded directly.
	mkCtx := func() expr.EvalContext {
		return expr.EvalContext{
			Scope: jsonpath.Scope{Root: doc, Current: doc},
		}
	}

	// 1. rows_from path: line 1 fits (~26B + \n), line 2 exceeds 35B cap inside EncodeJSONBounded.
	specRows, err := ir.DecodeJSON([]byte(`{"format":"ndjson","rows_from":"$.rows[*]","template":{"id":"${$.id}","v":"${$.v}"}}`))
	if err != nil {
		t.Fatalf("DecodeJSON specRows: %v", err)
	}
	crRows, err := render.CompileRenderer(specRows)
	if err != nil {
		t.Fatalf("CompileRenderer rows_from: %v", err)
	}
	crRows.MaxBytes = 35
	if _, _, err := crRows.Render(mkCtx()); !errors.Is(err, ir.ErrOutputTooLarge) && !errors.Is(err, render.ErrOutputTooLarge) {
		t.Fatalf("rows_from expected ErrOutputTooLarge, got %v", err)
	}

	// 2. array template path: exact 1-line fit leaves rem == 0 before line 2 (must not pass 0/unbounded).
	specArr, err := ir.DecodeJSON([]byte(`{"format":"ndjson","template":[{"id":"1"},{"id":"2"}]}`))
	if err != nil {
		t.Fatalf("DecodeJSON specArr: %v", err)
	}
	crArr, err := render.CompileRenderer(specArr)
	if err != nil {
		t.Fatalf("CompileRenderer array: %v", err)
	}
	crArr.MaxBytes = len(`{"id":"1"}` + "\n")
	if _, _, err := crArr.Render(mkCtx()); !errors.Is(err, render.ErrOutputTooLarge) {
		t.Fatalf("array exact rem==0 expected render.ErrOutputTooLarge, got %v", err)
	}

	// 3. single-object path: tighter than encoded object.
	specSingle, err := ir.DecodeJSON([]byte(`{"format":"ndjson","template":{"msg":"0123456789abcdef"}}`))
	if err != nil {
		t.Fatalf("DecodeJSON specSingle: %v", err)
	}
	crSingle, err := render.CompileRenderer(specSingle)
	if err != nil {
		t.Fatalf("CompileRenderer single: %v", err)
	}
	crSingle.MaxBytes = 10
	if _, _, err := crSingle.Render(mkCtx()); !errors.Is(err, ir.ErrOutputTooLarge) && !errors.Is(err, render.ErrOutputTooLarge) {
		t.Fatalf("single expected ErrOutputTooLarge, got %v", err)
	}
}

func TestLookupNullKeyDoesNotMatchEmptyStringEntry(t *testing.T) {
	tblObj, err := ir.DecodeJSON([]byte(`{"":"EMPTY_SENTINEL","EA":"EACH"}`))
	if err != nil {
		t.Fatalf("DecodeJSON tblObj: %v", err)
	}
	tbl, err := dict.ParseTable("uom", tblObj, 10)
	if err != nil {
		t.Fatalf("ParseTable: %v", err)
	}
	doc, err := ir.DecodeJSON([]byte(`{"k":null}`))
	if err != nil {
		t.Fatalf("DecodeJSON doc: %v", err)
	}
	ctx := expr.EvalContext{
		Scope:  jsonpath.Scope{Root: doc, Current: doc},
		Dicts:  dict.Catalog{Inline: map[string]dict.Table{"uom": tbl}},
		Budget: &expr.EvalBudget{MaxNodes: 1000, MaxOutputBytes: 1024},
	}

	// lookup("uom", null) must fail instead of returning EMPTY_SENTINEL.
	csStrict, err := expr.CompileString("${lookup('uom', $.k)}")
	if err != nil {
		t.Fatalf("CompileString strict: %v", err)
	}
	if val, err := csStrict.Eval(ctx); !errors.Is(err, dict.ErrUnmappedKey) || !strings.Contains(err.Error(), "<null>") {
		t.Fatalf("lookup(null) expected dict.ErrUnmappedKey with <null>, got val=%v err=%v", val, err)
	}

	// lookup_or("uom", null, "FALLBACK") must return FALLBACK instead of EMPTY_SENTINEL.
	csOr, err := expr.CompileString("${lookup_or('uom', $.k, 'FALLBACK')}")
	if err != nil {
		t.Fatalf("CompileString lookup_or: %v", err)
	}
	got, err := csOr.Eval(ctx)
	if err != nil {
		t.Fatalf("lookup_or(null) unexpected error: %v", err)
	}
	if got.Kind != ir.KindString || got.Str != "FALLBACK" {
		t.Fatalf("lookup_or(null) = %+v, want FALLBACK", got)
	}
}
