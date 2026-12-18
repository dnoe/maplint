package pipeline_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/pipeline"
	"github.com/dnoe/maplint/pkg/render"
)

func FuzzPipelineCompileAndEvaluate(f *testing.F) {
	f.Add([]byte(`{
  "outputs": [
    {"id": "j", "format": "json", "template": {"id": "${$.id}", "amt": "${dec_to_cents($.amt)}"}},
    {"id": "n", "format": "ndjson", "rows_from": "$.items[*]", "template": {"sku": "${$item.sku}"}},
    {"id": "c", "format": "csv", "rows_from": "$.items[*]", "columns": [{"header": "sku", "value": "${$item.sku}"}]},
    {"id": "t", "format": "tsv", "rows_from": "$.items[*]", "columns": [{"header": "sku", "value": "${$item.sku}"}]},
    {"id": "fw", "format": "fixed_width", "rows_from": "$.items[*]", "columns": [{"width": 8, "value": "${$item.sku}"}]},
    {"id": "x", "format": "xml", "xml_root": "order", "template": {"id": "${$.id}"}},
    {"id": "fm", "format": "form", "template": {"id": "${$.id}"}}
  ]
}`), []byte(`{"id":"PO-1","amt":"12.34","items":[{"sku":"SKU1"},{"sku":"SKU2"}]}`))

	f.Add([]byte(`
rules:
  - id: r1
    when:
      path: $.type
      op: eq
      value: order
    split: $.lines[*]
    outputs:
      - id: o1
        format: json
        template:
          line: "${$.sku}"
`), []byte(`{"type":"order","lines":[{"sku":"A"},{"sku":"B"}]}`))

	lim := pipeline.DefaultLimits()
	lim.MaxProgramBytes = 32 * 1024
	lim.MaxSplitItems = 64
	lim.MaxDispatchesPerEvent = 64
	lim.MaxEvalNodes = 5000
	lim.MaxTotalOutputBytes = 256 * 1024
	lim.MaxDispatchBytes = 64 * 1024

	f.Fuzz(func(t *testing.T, specRaw, payload []byte) {
		if len(specRaw) > 32*1024 || len(payload) > 32*1024 {
			return
		}
		prog, err := pipeline.Compile(specRaw, lim)
		if err != nil {
			return
		}
		if prog == nil {
			t.Fatal("nil CompiledProgram with nil error")
		}
		if !json.Valid(prog.NormalizedJSON) {
			t.Fatalf("CompiledProgram.NormalizedJSON is invalid JSON")
		}

		res, eerr := prog.Evaluate(pipeline.EvalInput{
			Ctx:         context.Background(),
			Payload:     payload,
			IncludeBody: true,
			Now:         func() time.Time { return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) },
		})
		if eerr != nil {
			return
		}
		if len(res.Dispatches) > lim.MaxDispatchesPerEvent {
			t.Fatalf("dispatches %d exceeded MaxDispatchesPerEvent %d", len(res.Dispatches), lim.MaxDispatchesPerEvent)
		}
		for _, d := range res.Dispatches {
			if len(d.Body) > lim.MaxDispatchBytes {
				t.Fatalf("dispatch %s body %d exceeded MaxDispatchBytes %d", d.OutputID, len(d.Body), lim.MaxDispatchBytes)
			}
			if d.Format == render.FormatJSON && len(d.Body) > 0 {
				if _, derr := ir.DecodeJSON(d.Body); derr != nil {
					t.Fatalf("JSON render produced invalid JSON: %v\nbody=%s", derr, d.Body)
				}
			}
		}
	})
}
