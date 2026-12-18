package expr

import (
	"context"
	"testing"
	"time"

	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
)

func FuzzExprCompileAndEval(f *testing.F) {
	f.Add("PO-${$.po_number}", `{"po_number":"88412","qty":3,"unit_price":"19.99"}`)
	f.Add("${dec_to_cents(dec_mul($.qty, $.unit_price))}", `{"qty":3,"unit_price":"19.99"}`)
	f.Add("${lookup_or('uom', $.uom, 'UNIT')}", `{"uom":"EA"}`)
	f.Add("${date_fmt($.d, 'YYYYMMDD', 'YYYY-MM-DD')}", `{"d":"20261214"}`)
	f.Add("${coalesce($.a, $.b, 'fallback')}", `{"b":"ok"}`)
	f.Add("${pad_left('42', 100000, '0')}", `{}`)
	f.Add("${hmac_sha256_hex('sec', $.msg)}", `{"msg":"hello"}`)

	dicts := dict.Catalog{
		Inline: map[string]dict.Table{
			"uom": {
				Name:    "uom",
				Entries: map[string]ir.Value{"EA": ir.String("EACH")},
			},
		},
	}

	f.Fuzz(func(t *testing.T, rawExpr string, rawJSON string) {
		if len(rawExpr) > 2048 || len(rawJSON) > 32*1024 {
			return
		}
		cs, err := CompileString(rawExpr)
		if err != nil {
			return
		}

		val, jerr := ir.DecodeJSON([]byte(rawJSON))
		if jerr != nil {
			val = ir.Object([]ir.Field{{Key: "msg", Val: ir.String(rawJSON)}})
		}

		ctx := EvalContext{
			Scope: jsonpath.Scope{
				Current: val,
				Root:    val,
				Headers: ir.Object([]ir.Field{{Key: "x-test", Val: ir.String("1")}}),
			},
			Dicts: dicts,
			Now:   func() time.Time { return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) },
			Budget: &EvalBudget{
				Ctx:            context.Background(),
				MaxNodes:       2000,
				MaxOutputBytes: 64 * 1024,
			},
		}

		v, err := cs.Eval(ctx)
		if err == nil {
			_ = IsTruthy(v)
		}
		ctx.Budget.Nodes = 0
		ctx.Budget.OutputBytes = 0
		out, serr := cs.EvalString(ctx)
		if serr == nil && len(out) > MaxOutputStrLen {
			t.Fatalf("EvalString output %d > MaxOutputStrLen %d", len(out), MaxOutputStrLen)
		}
	})
}
