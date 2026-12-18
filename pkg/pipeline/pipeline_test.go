package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dnoe/maplint/pkg/decimal"
	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/expr"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/pipeline"
	"github.com/dnoe/maplint/pkg/render"
)

func TestOutputShapedJSONSplitCrosswalkAndTee(t *testing.T) {
	progYAML := `
# X12 850 interchange -> burst transactions -> ERP JSON + Slack tee
maps:
  uom:
    EA: EACH
    CA: CASE
  partners:
    "08:925485US00":
      erp_id: CUST-10442
      terms: NET60
rules:
  - id: route_850
    name: Split and map 850 POs
    when:
      path: $.transaction_set
      op: eq
      value: "850"
    stop: true
    split: $.transactions[*]
    outputs:
      - id: erp_primary
        mode: primary
        target_url: https://api.spoolhook.dev/v1/in/q_orders
        format: json
        headers:
          X-Hook-Dedupe-Key: "${$.po_number}|${$root.sender_isa_id}"
          X-Hook-Ordering-Key: "${$root.sender_isa_id}"
        template:
          erp_order_id: "PO-${$.po_number}"
          customer_id: "${lookup('partners', $root.sender_isa_id).erp_id}"
          payment_terms: "${lookup('partners', $root.sender_isa_id, 'terms')}"
          warehouse: "${lookup('warehouses', $.ship_to_duns)}"
          order_date: "${date_fmt($.po_date, 'YYYYMMDD', 'YYYY-MM-DD')}"
          total_cents: "${dec_to_cents($.total_amount)}"
          lines:
            $map: $.lines[*]
            $as: line
            $template:
              seq: "${dec_add($line_index, 1)}"
              sku: "${coalesce($line.buyer_sku, $line.vendor_sku)}"
              uom: "${lookup_or('uom', $line.uom, 'UNIT')}"
              qty: "${$line.qty}"
              ext_cents: "${dec_to_cents(dec_mul($line.qty, $line.unit_price))}"
      - id: slack_tee
        mode: tee
        target_url: https://hooks.example.com/audit
        format: json
        template:
          text: "Mapped PO-${$.po_number} for ${lookup('partners', $root.sender_isa_id).erp_id}"
`

	prog, err := pipeline.Compile([]byte(progYAML), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Simulate Tier 2 shared dictionary for 'warehouses'
	whJSON, err := ir.DecodeJSON([]byte(`{"0078742031204": "DAL-DC3", "0078742039999": "NWK-DC1"}`))
	if err != nil {
		t.Fatalf("DecodeJSON wh: %v", err)
	}
	whTable, err := dict.ParseTable("warehouses", whJSON, 100)
	if err != nil {
		t.Fatalf("ParseTable: %v", err)
	}

	payload := []byte(`{
		"sender_isa_id": "08:925485US00",
		"transaction_set": "850",
		"transactions": [
			{
				"po_number": "88412",
				"po_date": "20261211",
				"ship_to_duns": "0078742031204",
				"total_amount": "59.97",
				"lines": [
					{"buyer_sku": "WMT-100", "uom": "CA", "qty": 3, "unit_price": "19.99"}
				]
			},
			{
				"po_number": "88413",
				"po_date": "20261212",
				"ship_to_duns": "0078742039999",
				"total_amount": 12.50,
				"lines": [
					{"vendor_sku": "VND-200", "uom": "BOX", "qty": 2, "unit_price": "6.25"}
				]
			}
		]
	}`)

	res, err := prog.Evaluate(pipeline.EvalInput{
		Payload:     payload,
		SharedDicts: map[string]dict.Table{"warehouses": whTable},
		IncludeBody: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !res.Matched || res.SplitTotal != 2 || res.PrimaryCount != 2 || res.TeeCount != 2 || len(res.Dispatches) != 4 {
		t.Fatalf("unexpected counts: %+v", res)
	}

	firstBody := string(res.Dispatches[0].Body)
	// Verify deterministic field order AND exact zero-float decimal arithmetic (3 * 19.99 = 59.97 -> 5997 cents, not 5996!)
	wantFirst := `{"erp_order_id":"PO-88412","customer_id":"CUST-10442","payment_terms":"NET60","warehouse":"DAL-DC3","order_date":"2026-12-11","total_cents":5997,"lines":[{"seq":1,"sku":"WMT-100","uom":"CASE","qty":3,"ext_cents":5997}]}`
	if firstBody != wantFirst {
		t.Fatalf("first primary body mismatch:\n got:  %s\n want: %s", firstBody, wantFirst)
	}
	if got := res.Dispatches[0].Headers["X-Hook-Dedupe-Key"]; got != "88412|08:925485US00" {
		t.Fatalf("unexpected dedupe header: %q", got)
	}

	thirdBody := string(res.Dispatches[2].Body)
	wantThird := `{"erp_order_id":"PO-88413","customer_id":"CUST-10442","payment_terms":"NET60","warehouse":"NWK-DC1","order_date":"2026-12-12","total_cents":1250,"lines":[{"seq":1,"sku":"VND-200","uom":"UNIT","qty":2,"ext_cents":1250}]}`
	if thirdBody != wantThird {
		t.Fatalf("second split primary body mismatch:\n got:  %s\n want: %s", thirdBody, wantThird)
	}
}

func TestAllSixOutputFormats(t *testing.T) {
	progJSONC := `{
		// Multi-output format showcase across NDJSON, CSV, Fixed-Width, XML, and Form
		"outputs": [
			{
				"id": "out_ndjson",
				"format": "ndjson",
				"rows_from": "$.items[*]",
				"template": {"sku": "${$item.sku}", "cents": "${dec_to_cents($item.price)}"},
			},
			{
				"id": "out_csv",
				"format": "csv",
				"delimiter": "|",
				"line_ending": "crlf",
				"rows_from": "$.items[*]",
				"columns": [
					{"name": "PO", "expr": "${$.po}"},
					{"name": "SKU", "expr": "${$item.sku}"},
					{"name": "PRICE", "expr": "${dec_fmt($item.price, 2)}"},
				],
			},
			{
				"id": "out_fixed",
				"format": "fixed_width",
				"rows_from": "$.items[*]",
				"header_columns": [
					{"name": "REC", "expr": "H", "width": 1},
					{"name": "PO", "expr": "${$.po}", "width": 10, "align": "left", "pad": " "},
				],
				"columns": [
					{"name": "REC", "expr": "D", "width": 1},
					{"name": "SKU", "expr": "${$item.sku}", "width": 6, "align": "left", "pad": " "},
					{"name": "CENTS", "expr": "${dec_to_cents($item.price)}", "width": 6, "align": "right", "pad": "0"},
				],
				"trailer_columns": [
					{"name": "REC", "expr": "T", "width": 1},
					{"name": "CNT", "expr": "${$row_count}", "width": 4, "align": "right", "pad": "0"},
				],
			},
			{
				"id": "out_xml",
				"format": "xml",
				"xml_root": "Order",
				"xml_declaration": true,
				"template": {
					"@id": "${$.po}",
					"Currency": "USD",
					"Line": {
						"$map": "$.items[*]",
						"$as": "it",
						"$template": {
							"@sku": "${$it.sku}",
							"#text": "${dec_fmt($it.price, 2)}"
						}
					}
				}
			},
			{
				"id": "out_form",
				"format": "form",
				"template": {
					"po_number": "${$.po}",
					"item_count": "${len($.items)}",
					"partner": "${$headers['x-partner']}"
				}
			}
		]
	}`

	prog, err := pipeline.Compile([]byte(progJSONC), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	hdrs := make(http.Header)
	hdrs.Set("X-Partner", "ACME & Co")
	res, err := prog.Evaluate(pipeline.EvalInput{
		Payload: []byte(`{"po":"PO900","items":[{"sku":"A1","price":"9.5"},{"sku":"B2","price":"104.25"}]}`),
		Headers: hdrs,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(res.Dispatches) != 5 {
		t.Fatalf("expected 5 dispatches, got %d", len(res.Dispatches))
	}

	// 1. NDJSON
	wantNDJSON := "{\"sku\":\"A1\",\"cents\":950}\n{\"sku\":\"B2\",\"cents\":10425}\n"
	if got := string(res.Dispatches[0].Body); got != wantNDJSON {
		t.Errorf("NDJSON mismatch:\n got:  %q\n want: %q", got, wantNDJSON)
	}

	// 2. Pipe-delimited CRLF CSV
	wantCSV := "PO|SKU|PRICE\r\nPO900|A1|9.50\r\nPO900|B2|104.25\r\n"
	if got := string(res.Dispatches[1].Body); got != wantCSV {
		t.Errorf("CSV mismatch:\n got:  %q\n want: %q", got, wantCSV)
	}

	// 3. Fixed-Width with H / D / T records
	wantFixed := "HPO900     \nDA1    000950\nDB2    010425\nT0002\n"
	if got := string(res.Dispatches[2].Body); got != wantFixed {
		t.Errorf("FixedWidth mismatch:\n got:  %q\n want: %q", got, wantFixed)
	}

	// 4. XML with @attr and #text
	wantXML := `<?xml version="1.0" encoding="UTF-8"?><Order id="PO900"><Currency>USD</Currency><Line sku="A1">9.50</Line><Line sku="B2">104.25</Line></Order>`
	if got := string(res.Dispatches[3].Body); got != wantXML {
		t.Errorf("XML mismatch:\n got:  %s\n want: %s", got, wantXML)
	}

	// 5. Form URL-encoded preserving declaration order
	wantForm := "po_number=PO900&item_count=2&partner=ACME+%26+Co"
	if got := string(res.Dispatches[4].Body); got != wantForm {
		t.Errorf("Form mismatch:\n got:  %s\n want: %s", got, wantForm)
	}
}

func TestStrictUnmappedKeyAndFixedWidthOverflow(t *testing.T) {
	prog, err := pipeline.Compile([]byte(`{
		"maps": {"partners": {"KNOWN": "C1"}},
		"outputs": [{
			"format": "json",
			"template": {"cust": "${lookup('partners', $.isa)}"}
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	_, err = prog.Evaluate(pipeline.EvalInput{Payload: []byte(`{"isa":"UNKNOWN_ISA"}`)})
	var unmapped *dict.UnmappedKeyError
	if !errors.As(err, &unmapped) || unmapped.Table != "partners" || unmapped.Key != "UNKNOWN_ISA" {
		t.Fatalf("expected *dict.UnmappedKeyError for partners/UNKNOWN_ISA, got %v", err)
	}

	// Fixed-width overflow without truncate:true must error cleanly rather than silently corrupt amounts
	fwProg, err := pipeline.Compile([]byte(`{
		"outputs": [{
			"format": "fixed_width",
			"columns": [{"name": "AMT", "expr": "${$.cents}", "width": 4, "align": "right", "pad": "0"}]
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile fw: %v", err)
	}
	_, err = fwProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{"cents": 123456}`)})
	if !errors.Is(err, render.ErrColumnOverflow) {
		t.Fatalf("expected ErrColumnOverflow, got %v", err)
	}

	// Inline Tier 1 overrides Shared Tier 2 for colliding keys
	sharedObj, _ := ir.DecodeJSON([]byte(`{"KNOWN": "SHARED_OLD", "ONLY_SHARED": "C2"}`))
	sharedTbl, _ := dict.ParseTable("partners", sharedObj, 10)
	overrideProg, _ := pipeline.Compile([]byte(`{
		"maps": {"partners": {"KNOWN": "INLINE_NEW"}},
		"outputs": [{"format": "json", "template": {"a": "${lookup('partners', 'KNOWN')}", "b": "${lookup('partners', 'ONLY_SHARED')}"}}]
	}`), pipeline.DefaultLimits())
	res, err := overrideProg.Evaluate(pipeline.EvalInput{
		Payload:     []byte(`{}`),
		SharedDicts: map[string]dict.Table{"partners": sharedTbl},
	})
	if err != nil {
		t.Fatalf("Evaluate override: %v", err)
	}
	if !strings.Contains(string(res.Dispatches[0].Body), `"a":"INLINE_NEW","b":"C2"`) {
		t.Fatalf("unexpected override body: %s", string(res.Dispatches[0].Body))
	}
}

func TestDoSAndInjectionHardening(t *testing.T) {
	// 1. replace(big, "", big) must reject BEFORE allocating 68 GiB, completing in milliseconds.
	start := time.Now()
	repProg, err := pipeline.Compile([]byte(`{
		"outputs": [{
			"format": "json",
			"template": {"s": "${replace(pad_left('a', 4096, 'b'), '', pad_left('x', 4096, 'y'))}"}
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile replace: %v", err)
	}
	if _, err := repProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err == nil {
		t.Fatalf("expected replace explosion error")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("replace bomb took too long (%v)", elapsed)
	}

	// 2. Chained base64_enc exceeds MaxOutputStrLen before encoding multi-MiB string.
	b64Expr := "concat(pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'),pad_left('a',4096,'a'))"
	for range 8 {
		b64Expr = "base64_enc(" + b64Expr + ")"
	}
	b64Prog, err := pipeline.Compile([]byte(`{"outputs":[{"format":"json","template":{"v":"${`+b64Expr+`}"}}]}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile base64 chain: %v", err)
	}
	if _, err := b64Prog.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err == nil {
		t.Fatalf("expected base64 chain size error")
	}

	// 3. 5x nested $map rejected at compile time (MaxMapNesting = 3).
	nestedMap := `{"$map": "$.items[*]", "$template": {"nested": {"$map": "$.items[*]", "$template": {"n2": {"$map": "$.items[*]", "$template": {"n3": {"$map": "$.items[*]", "$template": {"id": 1}}}}}}}}`
	if _, err := pipeline.Compile([]byte(`{"outputs":[{"format":"json","template":`+nestedMap+`}]}`), pipeline.DefaultLimits()); !errors.Is(err, render.ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for >3 nested $map, got %v", err)
	}

	// 4. 3x nested $map over 50 items hits MaxEvalNodes budget quickly and respects context cancellation.
	items := make([]int, 50)
	itemsJSON, _ := json.Marshal(items)
	payload3Level := []byte(`{"a":` + string(itemsJSON) + `}`)
	limLowNodes := pipeline.DefaultLimits()
	limLowNodes.MaxEvalNodes = 5000
	deepMap := `{"$map":"$.a[*]","$template":{"$map":"$.a[*]","$template":{"$map":"$.a[*]","$template":"${$item}"}}}`
	map3Prog, err := pipeline.Compile([]byte(`{"outputs":[{"format":"json","template":`+deepMap+`}]}`), limLowNodes)
	if err != nil {
		t.Fatalf("Compile 3-level map: %v", err)
	}
	if _, err := map3Prog.Evaluate(pipeline.EvalInput{Ctx: context.Background(), Payload: payload3Level}); err == nil {
		t.Fatalf("expected MaxEvalNodes budget error on 50^3 map")
	}

	// 5. Fixed-width multi-MiB buffer (10,000 rows * 256 bytes > 1 MiB cap) fails cleanly.
	items10k := make([]int, 10000)
	items10kJSON, _ := json.Marshal(items10k)
	cols := make([]map[string]any, 4)
	for i := range cols {
		cols[i] = map[string]any{"name": "C", "expr": "x", "width": 128}
	}
	colsJSON, _ := json.Marshal(cols)
	fwBigProg, err := pipeline.Compile([]byte(`{"outputs":[{"format":"fixed_width","rows_from":"$.a[*]","columns":`+string(colsJSON)+`}]}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile big fixed_width: %v", err)
	}
	if _, err := fwBigProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{"a":` + string(items10kJSON) + `}`)}); err == nil {
		t.Fatalf("expected fixed_width output byte cap error")
	}

	// 6. split * outputs capped by MaxDispatchesPerEvent.
	limFan := pipeline.DefaultLimits()
	limFan.MaxDispatchesPerEvent = 3
	fanProg, err := pipeline.Compile([]byte(`{"split":"$.a[*]","outputs":[{"format":"json","template":{"v":1}},{"format":"json","template":{"v":2}}]}`), limFan)
	if err != nil {
		t.Fatalf("Compile fan: %v", err)
	}
	if _, err := fanProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{"a":[1,2]}`)}); !errors.Is(err, pipeline.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded on 4 dispatches > 3, got %v", err)
	}

	// 7. Chained dec_mul overflow on 1e300 fails cleanly instead of producing multi-MB big.Int.
	mulExpr := "'1e300'"
	for range 5 {
		mulExpr = "dec_mul(" + mulExpr + ", " + mulExpr + ")"
	}
	mulProg, err := pipeline.Compile([]byte(`{"outputs":[{"format":"json","template":{"n":"${`+mulExpr+`}"}}]}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile dec_mul: %v", err)
	}
	if _, err := mulProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err == nil {
		t.Fatalf("expected decimal magnitude limit error on chained dec_mul")
	}

	// 8. Malformed XML tags, invalid content_type, and blocked custom headers are rejected at compile time.
	badSpecs := []string{
		`{"outputs":[{"format":"xml","xml_root":"Order\n","template":{"x":1}}]}`,
		`{"outputs":[{"format":"xml","xml_root":"a::b","template":{"x":1}}]}`,
		`{"outputs":[{"format":"xml","xml_root":"a:","template":{"x":1}}]}`,
		`{"outputs":[{"format":"json","content_type":"application/json\r\nX-Evil: 1","template":{"x":1}}]}`,
		`{"outputs":[{"format":"json","content_type":"not-a-valid-mime","template":{"x":1}}]}`,
		`{"outputs":[{"format":"json","headers":{"Authorization":"Bearer x"},"template":{"x":1}}]}`,
		`{"outputs":[{"format":"json","headers":{"X-Forwarded-For":"127.0.0.1"},"template":{"x":1}}]}`,
		`{"outputs":[{"format":"json","headers":{"X-SieveHook-Signature":"sig"},"template":{"x":1}}]}`,
	}
	for i, raw := range badSpecs {
		if _, err := pipeline.Compile([]byte(raw), pipeline.DefaultLimits()); err == nil {
			t.Fatalf("bad spec #%d unexpectedly compiled: %s", i, raw)
		}
	}

	// 9. CSV formula neutralization neutralizes =CMD|... while preserving negative decimal numbers like -19.99.
	csvProg, err := pipeline.Compile([]byte(`{
		"outputs": [{
			"format": "csv",
			"include_header": false,
			"escape_formulas": true,
			"columns": [
				{"name": "cmd", "expr": "${$.cmd}"},
				{"name": "amt", "expr": "${$.amt}"}
			]
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile csv escape: %v", err)
	}
	csvRes, err := csvProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{"cmd":"=CMD|' /C calc'!A0","amt":-19.99}`)})
	if err != nil {
		t.Fatalf("Evaluate csv escape: %v", err)
	}
	csvStr := strings.TrimSpace(string(csvRes.Dispatches[0].Body))
	if !strings.HasPrefix(csvStr, "'=CMD|") || !strings.HasSuffix(csvStr, ",-19.99") {
		t.Fatalf("unexpected csv formula escape output: %q", csvStr)
	}
}

func TestHeaderLimitsAndHeapCap(t *testing.T) {
	// 1. >32 headers rejected at Compile time.
	hdrs33 := make(map[string]string, 33)
	for i := range 33 {
		hdrs33[fmt.Sprintf("X-Hdr-%02d", i)] = "v"
	}
	spec33, _ := json.Marshal(map[string]any{
		"outputs": []map[string]any{{
			"format":   "json",
			"headers":  hdrs33,
			"template": map[string]any{"ok": true},
		}},
	})
	if _, err := pipeline.Compile(spec33, pipeline.DefaultLimits()); !errors.Is(err, pipeline.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for 33 headers, got %v", err)
	}

	// 2. Exactly 32 headers compile and evaluate cleanly.
	hdrs32 := make(map[string]string, 32)
	for i := range 32 {
		hdrs32[fmt.Sprintf("X-Hdr-%02d", i)] = "v"
	}
	spec32, _ := json.Marshal(map[string]any{
		"outputs": []map[string]any{{
			"format":   "json",
			"headers":  hdrs32,
			"template": map[string]any{"ok": true},
		}},
	})
	prog32, err := pipeline.Compile(spec32, pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("expected 32 headers to compile, got %v", err)
	}
	if _, err := prog32.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err != nil {
		t.Fatalf("expected 32 headers to evaluate, got %v", err)
	}

	// 3. >4096B header value fails Evaluate on first dispatch in <2 MiB total allocation even with 50 split items.
	bigValSpec := []byte(`{
		"split": "$.items[*]",
		"outputs": [{
			"format": "json",
			"headers": {"X-Huge": "${concat(pad_left('a', 4096, 'a'), 'x')}"},
			"template": {"ok": true}
		}]
	}`)
	bigValProg, err := pipeline.Compile(bigValSpec, pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile bigValSpec: %v", err)
	}
	splitPayload, _ := json.Marshal(map[string]any{"items": make([]int, 50)})
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = bigValProg.Evaluate(pipeline.EvalInput{Payload: splitPayload})
	runtime.ReadMemStats(&after)
	if !errors.Is(err, pipeline.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for >4096B header value, got %v", err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta >= 2<<20 {
		t.Fatalf("expected <2 MiB allocated on oversized header fail-fast, got %d bytes", delta)
	}

	// 4. Total header bytes per dispatch >16384 fails Evaluate (5 headers * 4000B = 20000B).
	hdrs20k := make(map[string]string, 5)
	for i := range 5 {
		hdrs20k[fmt.Sprintf("X-K-%d", i)] = "${pad_left('a', 4000, 'a')}"
	}
	spec20k, _ := json.Marshal(map[string]any{
		"outputs": []map[string]any{{
			"format":   "json",
			"headers":  hdrs20k,
			"template": map[string]any{"ok": true},
		}},
	})
	prog20k, err := pipeline.Compile(spec20k, pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile spec20k: %v", err)
	}
	if _, err := prog20k.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); !errors.Is(err, pipeline.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for >16384B total headers, got %v", err)
	}

	// 5. Header bytes charge against EvalBudget MaxTotalOutputBytes across splits.
	limBudget := pipeline.DefaultLimits()
	limBudget.MaxTotalOutputBytes = 4096
	budgetSpec := []byte(`{
		"split": "$.items[*]",
		"outputs": [{
			"format": "json",
			"headers": {"X-Chunk": "${pad_left('a', 2000, 'a')}"},
			"template": {"i": 1}
		}]
	}`)
	budgetProg, err := pipeline.Compile(budgetSpec, limBudget)
	if err != nil {
		t.Fatalf("Compile budgetSpec: %v", err)
	}
	split3Payload := []byte(`{"items":[1,2,3]}`)
	if _, err := budgetProg.Evaluate(pipeline.EvalInput{Payload: split3Payload}); !errors.Is(err, pipeline.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded when cumulative headers exceed MaxTotalOutputBytes, got %v", err)
	}
}

func TestRFC8259NumberValidation(t *testing.T) {
	valid := []string{"0", "-0", "42", "-19.99", "0.5", "1e5", "1E+5", "1.23e-4", "1e05"}
	for _, s := range valid {
		if err := decimal.ValidateJSONNumber(s); err != nil {
			t.Errorf("expected ValidateJSONNumber(%q) valid, got %v", s, err)
		}
	}

	invalid := []string{"", "-", "+12", ".5", "-.5", "12.", "-12.", "-0.", "12.e5", "00", "007", "-007", "01.5", "1e", "1e+", "1e-", "1e301", "1e-301", "1e5.2"}
	for _, s := range invalid {
		if err := decimal.ValidateJSONNumber(s); err == nil {
			t.Errorf("expected ValidateJSONNumber(%q) to fail", s)
		}
	}

	for _, bad := range []string{"12.", "007", "+12", ".5"} {
		if _, err := ir.Number(bad); err == nil {
			t.Errorf("expected ir.Number(%q) to fail", bad)
		}
	}
	if _, err := ir.EncodeJSON(ir.Value{Kind: ir.KindNumber, Num: "12."}, false); err == nil {
		t.Errorf("expected ir.EncodeJSON on malformed KindNumber to fail")
	}

	// Bad numeric expressions and trailing dot/member tricks on literals must fail compilation.
	badExprs := []string{
		"${12.}",
		"${12.e5}",
		"${007}",
		"${+12}",
		"${.5}",
		"${12.foo}",
		"${12.3.4}",
	}
	for _, e := range badExprs {
		specBytes, _ := json.Marshal(map[string]any{
			"outputs": []map[string]any{{
				"format":   "json",
				"template": map[string]any{"v": e},
			}},
		})
		if _, err := pipeline.Compile(specBytes, pipeline.DefaultLimits()); err == nil {
			t.Errorf("expected expression %s to fail Compile", e)
		}
	}

	// Valid numeric expressions, postfix member on call, and decimal arithmetic builtins on human formats still work.
	goodProg, err := pipeline.Compile([]byte(`{
		"maps": {"m": {"k": {"f": "ok"}}},
		"outputs": [
			{
				"id": "j",
				"format": "json",
				"template": {
					"a": "${12}",
					"b": "${-19.99}",
					"c": "${1e5}",
					"d": "${lookup('m', 'k').f}",
					"e": "${dec_add('007', '.5')}",
					"f": "${dec_add('+12', '1.5')}"
				}
			},
			{
				"id": "nd",
				"format": "ndjson",
				"rows_from": "$.rows[*]",
				"template": {"n": "${$item.n}", "s": "${12}", "neg": "${-19.99}"}
			}
		]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile good numeric exprs: %v", err)
	}
	goodRes, err := goodProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{"rows":[{"n":0.5},{"n":1.25}]}`)})
	if err != nil {
		t.Fatalf("Evaluate good numeric exprs: %v", err)
	}
	if !json.Valid(goodRes.Dispatches[0].Body) {
		t.Fatalf("FormatJSON produced invalid JSON: %s", goodRes.Dispatches[0].Body)
	}
	var parsed map[string]any
	dec := json.NewDecoder(bytes.NewReader(goodRes.Dispatches[0].Body))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("strict Decode FormatJSON failed: %v (%s)", err, goodRes.Dispatches[0].Body)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(goodRes.Dispatches[1].Body), []byte("\n")) {
		var row map[string]any
		rdec := json.NewDecoder(bytes.NewReader(line))
		rdec.UseNumber()
		if err := rdec.Decode(&row); err != nil {
			t.Fatalf("strict Decode FormatNDJSON line failed: %v (%s)", err, line)
		}
	}

	// Non-RFC-8259 scalar literals in YAML specs stay strings and serialize as valid JSON strings.
	yamlProg, err := pipeline.Compile([]byte(`
outputs:
  - format: json
    template:
      trailing_dot: 12.
      dot_exp: 12.e5
      leading_zero: 007
      leading_plus: +12
      leading_dot: .5
      valid_neg: -19.99
`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile YAML edge numbers: %v", err)
	}
	yamlRes, err := yamlProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)})
	if err != nil {
		t.Fatalf("Evaluate YAML edge numbers: %v", err)
	}
	wantYAMLBody := `{"trailing_dot":"12.","dot_exp":"12.e5","leading_zero":"007","leading_plus":"+12","leading_dot":".5","valid_neg":-19.99}`
	if got := string(yamlRes.Dispatches[0].Body); got != wantYAMLBody {
		t.Fatalf("YAML edge numbers mismatch:\n got:  %s\n want: %s", got, wantYAMLBody)
	}
	var yamlParsed map[string]any
	ydec := json.NewDecoder(bytes.NewReader(yamlRes.Dispatches[0].Body))
	ydec.UseNumber()
	if err := ydec.Decode(&yamlParsed); err != nil {
		t.Fatalf("strict Decode YAML JSON output failed: %v", err)
	}
}

func TestYAMLSeqExprIRAndCompileValidations(t *testing.T) {
	// 1. YAML - when: / - $if: nested blocks followed by sibling keys (outputs:, $then:, $else:)
	yamlNested := `
rules:
  - when:
      path: $.kind
      op: eq
      value: order
    outputs:
      - format: json
        template:
          items: "${$.items[*].sku}"
          has_items: "${exists($.items[*])}"
          has_null: "${exists($.null_field)}"
          has_empty_str: "${exists($.empty_str)}"
          uom_pass: "${lookup_pass('uom', $.uom)}"
          amt_num_if:
            $if: "${$.num_zero}"
            $then: "yes"
            $else: "no"
          amt_str_if:
            $if: "${$.str_zero}"
            $then: "yes"
            $else: "no"
          arr_if:
            $if: "${$.non_empty_arr}"
            $then: "yes"
            $else: "no"
          obj_if:
            $if: "${$.non_empty_obj}"
            $then: "yes"
            $else: "no"
          sum18: "${dec_add('1.000000000000000001', '2.000000000000000002')}"
          sub18: "${dec_sub('3.000000000000000005', '1.000000000000000002')}"
          mul18: "${dec_mul('0.000000001', '0.000000002')}"
          abs18: "${dec_abs('-0.000000000000000007')}"
          hdr_multi: "${$headers['x-tag']}"
`
	prog, err := pipeline.Compile([]byte(yamlNested), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile YAML - when: / - $if: failed: %v", err)
	}
	bomJSON := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
		"kind": "order",
		"items": [],
		"null_field": null,
		"empty_str": "",
		"uom": null,
		"num_zero": 0.00,
		"str_zero": "0.00",
		"non_empty_arr": [1],
		"non_empty_obj": {"k": "v"}
	}`)...)
	hdrs := http.Header{
		"X-Tag":   []string{"alpha", "beta"},
		"X-Alpha": []string{"first"},
	}
	res, err := prog.Evaluate(pipeline.EvalInput{
		Payload: bomJSON,
		Headers: hdrs,
	})
	if err != nil {
		t.Fatalf("Evaluate failed: %v", err)
	}
	wantBody := `{"items":[],"has_items":false,"has_null":false,"has_empty_str":true,"uom_pass":null,"amt_num_if":"no","amt_str_if":"no","arr_if":"yes","obj_if":"yes","sum18":3.000000000000000003,"sub18":2.000000000000000003,"mul18":0.000000000000000002,"abs18":0.000000000000000007,"hdr_multi":"alpha, beta"}`
	if got := string(res.Dispatches[0].Body); got != wantBody {
		t.Fatalf("pipeline eval mismatch:\n got:  %s\n want: %s", got, wantBody)
	}

	// Verify YAML sequence - $if: / $then: / $else: and duplicate key rejection
	yamlSeqIf := `
outputs:
  - format: json
    template:
      - $if:
          path: $.ok
          op: eq
          value: true
        $then: "YES"
        $else: "NO"
`
	ifProg, err := pipeline.Compile([]byte(yamlSeqIf), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile yamlSeqIf: %v", err)
	}
	ifRes, err := ifProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{"ok":true}`)})
	if err != nil || string(ifRes.Dispatches[0].Body) != `["YES"]` {
		t.Fatalf("yamlSeqIf eval unexpected: body=%s err=%v", ifRes.Dispatches[0].Body, err)
	}

	yamlDupKey := `
rules:
  - when:
      path: $.a
      op: eq
      value: 1
    when:
      path: $.b
      op: eq
      value: 2
    outputs:
      - format: json
        template: {"ok": true}
`
	if _, err := pipeline.Compile([]byte(yamlDupKey), pipeline.DefaultLimits()); err == nil {
		t.Fatalf("expected duplicate key in YAML sequence item to fail Compile")
	}

	// 2. Deterministic sorted $headers ordering when inspected as object
	hdrDumpProg, err := pipeline.Compile([]byte(`{"outputs":[{"format":"json","template":{"h":"${$headers}"}}]}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		hdrOut, err := hdrDumpProg.Evaluate(pipeline.EvalInput{
			Payload: []byte(`{}`),
			Headers: http.Header{"Z-Last": []string{"z"}, "A-First": []string{"a1", "a2"}, "M-Mid": []string{"m"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := string(hdrOut.Dispatches[0].Body); got != `{"h":{"a-first":"a1, a2","m-mid":"m","z-last":"z"}}` {
			t.Fatalf("expected sorted deterministic $headers, got %s", got)
		}
	}

	// 3. date_fmt / now_fmt reject unknown non-Go tokens like YYYY/MM/DD
	for _, exprStr := range []string{
		`${date_fmt('2026-12-12', 'YYYY-MM-DD', 'YYYY/MM/DD')}`,
		`${date_fmt('2026/12/12', 'YYYY/MM/DD', 'YYYY-MM-DD')}`,
		`${now_fmt('YYYY/MM/DD')}`,
	} {
		specBytes, _ := json.Marshal(map[string]any{
			"outputs": []map[string]any{{"format": "json", "template": map[string]any{"d": exprStr}}},
		})
		p, err := pipeline.Compile(specBytes, pipeline.DefaultLimits())
		if err != nil {
			t.Fatalf("Compile %s: %v", exprStr, err)
		}
		if _, err := p.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err == nil {
			t.Fatalf("expected date format token error for %s", exprStr)
		}
	}

	// 4. Compile-time validations: XML names/@attr, CSV delimiters, var names, $map/$if keys, $omit_nulls
	invalidSpecs := []string{
		// Bad XML tag & @attr at compile time
		`{"outputs":[{"format":"xml","template":{"bad tag":"x"}}]}`,
		`{"outputs":[{"format":"xml","template":{"ok":{"@bad attr":"1"}}}]}`,
		`{"outputs":[{"format":"xml","template":{"ok":{"@":"1"}}}]}`,
		// Bad CSV delimiters
		`{"outputs":[{"format":"csv","delimiter":"\"","columns":[{"name":"a","expr":"1"}]}]}`,
		`{"outputs":[{"format":"csv","delimiter":"\n","columns":[{"name":"a","expr":"1"}]}]}`,
		`{"outputs":[{"format":"csv","delimiter":"\r","columns":[{"name":"a","expr":"1"}]}]}`,
		// Invalid $as, row_var, split_var
		`{"outputs":[{"format":"json","template":{"$map":"$.a[*]","$as":"root","$template":"1"}}]}`,
		`{"outputs":[{"format":"json","template":{"$map":"$.a[*]","$as":"headers","$template":"1"}}]}`,
		`{"outputs":[{"format":"json","template":{"$map":"$.a[*]","$as":"1bad","$template":"1"}}]}`,
		`{"outputs":[{"format":"csv","row_var":"root","columns":[{"name":"a","expr":"1"}]}]}`,
		`{"outputs":[{"format":"csv","row_var":"bad-var","columns":[{"name":"a","expr":"1"}]}]}`,
		`{"split":"$.a[*]","split_var":"headers","outputs":[{"format":"json","template":{"v":1}}]}`,
		`{"split":"$.a[*]","split_var":"9nope","outputs":[{"format":"json","template":{"v":1}}]}`,
		// Unknown $map / $if keys and non-bool $omit_nulls
		`{"outputs":[{"format":"json","template":{"$map":"$.a[*]","$template":"1","$bogus":true}}]}`,
		`{"outputs":[{"format":"json","template":{"$if":"${true}","$then":"1","$bogus":true}}]}`,
		`{"outputs":[{"format":"json","template":{"$omit_nulls":"yes","a":1}}]}`,
	}
	for i, raw := range invalidSpecs {
		if _, err := pipeline.Compile([]byte(raw), pipeline.DefaultLimits()); err == nil {
			t.Fatalf("invalid compile spec #%d unexpectedly compiled: %s", i, raw)
		}
	}

	// Valid #text in XML compiles and renders cleanly
	xmlOK, err := pipeline.Compile([]byte(`{"outputs":[{"format":"xml","xml_root":"Order","template":{"Line":{"@id":"1","#text":"val"}}}]}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("expected valid XML with @attr and #text to compile: %v", err)
	}
	if _, err := xmlOK.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err != nil {
		t.Fatalf("XML evaluate failed: %v", err)
	}
}

func TestNonXMLTemplatesAllowArbitraryKeys(t *testing.T) {
	tmplRaw := json.RawMessage(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"$id": "${$.id}",
		"0": "zero",
		"line_items[0][price]": "${$.price}",
		"metadata[po_number]": "${$.po}",
		"urn:ietf:params:scim:schemas:core:2.0:User": "${$.user}",
		"foo/bar": "slash",
		"first name": "Jane",
		"-neg": 1,
		"価格": "ok"
	}`)
	for _, format := range []string{"json", "ndjson", "form"} {
		specBytes, _ := json.Marshal(map[string]any{
			"outputs": []map[string]any{{
				"format":   format,
				"template": tmplRaw,
			}},
		})
		prog, err := pipeline.Compile(specBytes, pipeline.DefaultLimits())
		if err != nil {
			t.Fatalf("format %q unexpectedly failed Compile with non-XML keys: %v", format, err)
		}
		res, err := prog.Evaluate(pipeline.EvalInput{
			Payload: []byte(`{"id":"id-1","price":"19.99","po":"PO-9","user":"alice"}`),
		})
		if err != nil {
			t.Fatalf("format %q Evaluate failed: %v", format, err)
		}
		if len(res.Dispatches) != 1 || len(res.Dispatches[0].Body) == 0 {
			t.Fatalf("format %q expected 1 non-empty dispatch, got %+v", format, res.Dispatches)
		}
	}

	// FormatXML must still reject non-XML keys and @attr names at compile time and render time.
	for _, badXML := range []string{
		`{"outputs":[{"format":"xml","template":{"$schema":"x"}}]}`,
		`{"outputs":[{"format":"xml","template":{"urn:a:b:c":"x"}}]}`,
		`{"outputs":[{"format":"xml","template":{"item":{"@line[0]":"1"}}}]}`,
	} {
		if _, err := pipeline.Compile([]byte(badXML), pipeline.DefaultLimits()); err == nil {
			t.Fatalf("expected FormatXML to reject %s", badXML)
		}
	}
}

func TestEvalBudgetMaterializedASTBounds(t *testing.T) {
	// 1. 2-level nested $map (100x100) calling replace on 16 KiB string under Playground limits.
	pgLim := pipeline.Limits{
		MaxProgramBytes:       64 * 1024,
		MaxRules:              16,
		MaxOutputsPerRoute:    8,
		MaxSplitItems:         50,
		MaxInlineMapEntries:   500,
		MaxInlineMapBytes:     32 * 1024,
		RequireTargetURL:      false,
		MaxDispatchesPerEvent: 32,
		MaxEvalNodes:          50000,
		MaxTotalOutputBytes:   1 << 20,
		MaxDispatchBytes:      1 << 20,
	}
	spec2Lvl := []byte(`{
		"outputs": [{
			"format": "json",
			"template": {
				"$map": "$.a[*]",
				"$template": {
					"$map": "$root.a[*]",
					"$template": "${replace($root.s, 'a', 'aaaaaaaaaaaaaaaa')}"
				}
			}
		}]
	}`)
	prog2, err := pipeline.Compile(spec2Lvl, pgLim)
	if err != nil {
		t.Fatalf("Compile spec2Lvl: %v", err)
	}
	arr100 := make([]int, 100)
	payload16K, _ := json.Marshal(map[string]any{
		"s": strings.Repeat("a", 16384),
		"a": arr100,
	})
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = prog2.Evaluate(pipeline.EvalInput{Payload: payload16K})
	runtime.GC()
	runtime.ReadMemStats(&after)
	if !errors.Is(err, expr.ErrBudgetBytes) {
		t.Fatalf("expected expr.ErrBudgetBytes under playground limits, got %v", err)
	}
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc >= 10<<20 {
		t.Fatalf("2-level nested $map heap delta too large: %d bytes", after.HeapAlloc-before.HeapAlloc)
	}

	// 2. 3-level nested $map (38x38x38) under DefaultLimits().
	spec3Lvl := []byte(`{
		"outputs": [{
			"format": "json",
			"template": {
				"$map": "$.a[*]",
				"$template": {
					"$map": "$root.a[*]",
					"$template": {
						"$map": "$root.a[*]",
						"$template": "${replace($root.s, 'a', 'aaaaaaaaaaaaaaaa')}"
					}
				}
			}
		}]
	}`)
	prog3, err := pipeline.Compile(spec3Lvl, pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile spec3Lvl: %v", err)
	}
	payload38, _ := json.Marshal(map[string]any{
		"s": strings.Repeat("a", 16384),
		"a": make([]int, 38),
	})
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err = prog3.Evaluate(pipeline.EvalInput{Payload: payload38})
	runtime.GC()
	runtime.ReadMemStats(&after)
	if !errors.Is(err, expr.ErrBudgetBytes) {
		t.Fatalf("expected expr.ErrBudgetBytes under DefaultLimits, got %v", err)
	}
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc >= 10<<20 {
		t.Fatalf("3-level nested $map heap delta too large: %d bytes", after.HeapAlloc-before.HeapAlloc)
	}

	// 3. split_part on a 256 KiB string with empty and non-empty separators stays bounded.
	splitProg, err := pipeline.Compile([]byte(`{
		"outputs": [{
			"format": "json",
			"template": {
				"empty_sep": "${split_part($.big, '', 5)}",
				"comma_sep": "${split_part($.csv, ',', 2)}"
			}
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile splitProg: %v", err)
	}
	big256 := strings.Repeat("x", 256*1024-6)
	bigPayload, _ := json.Marshal(map[string]any{
		"big": "abcdef" + big256,
		"csv": "p0,p1,p2," + strings.Repeat("z,", 120000),
	})
	splitRes, err := splitProg.Evaluate(pipeline.EvalInput{Payload: bigPayload})
	if err != nil {
		t.Fatalf("splitProg Evaluate failed: %v", err)
	}
	if got := string(splitRes.Dispatches[0].Body); got != `{"empty_sep":"f","comma_sep":"p2"}` {
		t.Fatalf("unexpected split_part result: %s", got)
	}
}

func TestWildcardEvalSequenceUnfoldsSingleObject(t *testing.T) {
	progMap, err := pipeline.Compile([]byte(`{
		"outputs": [{
			"format": "json",
			"template": {
				"lines": {
					"$map": "$.invoice.line[*]",
					"$as": "ln",
					"$template": {"sku": "${$ln.@sku}", "qty": "${$ln.qty}"}
				},
				"exists_wild": "${exists($.invoice.line[*])}"
			}
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile progMap: %v", err)
	}
	progSplit, err := pipeline.Compile([]byte(`{
		"split": "$.invoice.line[*]",
		"outputs": [{
			"format": "json",
			"template": {"sku": "${$.@sku}", "qty": "${$.qty}"}
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile progSplit: %v", err)
	}
	progRows, err := pipeline.Compile([]byte(`{
		"outputs": [{
			"format": "ndjson",
			"rows_from": "$.invoice.line[*]",
			"row_var": "ln",
			"template": {"sku": "${$ln.@sku}", "qty": "${$ln.qty}"}
		}]
	}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("Compile progRows: %v", err)
	}

	singlePayload := []byte(`{"invoice":{"line":{"@sku":"A1","qty":"2"}}}`)
	resMapSingle, err := progMap.Evaluate(pipeline.EvalInput{Payload: singlePayload})
	if err != nil {
		t.Fatalf("progMap single: %v", err)
	}
	if got := string(resMapSingle.Dispatches[0].Body); got != `{"lines":[{"sku":"A1","qty":"2"}],"exists_wild":false}` {
		t.Fatalf("single-object $map wildcard mismatch: %s", got)
	}
	resSplitSingle, err := progSplit.Evaluate(pipeline.EvalInput{Payload: singlePayload})
	if err != nil || len(resSplitSingle.Dispatches) != 1 || string(resSplitSingle.Dispatches[0].Body) != `{"sku":"A1","qty":"2"}` {
		t.Fatalf("single-object split wildcard mismatch: dispatches=%+v err=%v", resSplitSingle.Dispatches, err)
	}
	resRowsSingle, err := progRows.Evaluate(pipeline.EvalInput{Payload: singlePayload})
	if err != nil || string(resRowsSingle.Dispatches[0].Body) != "{\"sku\":\"A1\",\"qty\":\"2\"}\n" {
		t.Fatalf("single-object rows_from wildcard mismatch: %q err=%v", string(resRowsSingle.Dispatches[0].Body), err)
	}

	multiPayload := []byte(`{"invoice":{"line":[{"@sku":"A1","qty":"2"},{"@sku":"A2","qty":"1"}]}}`)
	resMapMulti, err := progMap.Evaluate(pipeline.EvalInput{Payload: multiPayload})
	if err != nil || string(resMapMulti.Dispatches[0].Body) != `{"lines":[{"sku":"A1","qty":"2"},{"sku":"A2","qty":"1"}],"exists_wild":true}` {
		t.Fatalf("multi-item $map wildcard mismatch: %s err=%v", string(resMapMulti.Dispatches[0].Body), err)
	}

	for _, emptyPayload := range [][]byte{
		[]byte(`{"invoice":{"line":[]}}`),
		[]byte(`{"invoice":{"line":null}}`),
		[]byte(`{"invoice":{}}`),
	} {
		resEmpty, err := progMap.Evaluate(pipeline.EvalInput{Payload: emptyPayload})
		if err != nil || string(resEmpty.Dispatches[0].Body) != `{"lines":[],"exists_wild":false}` {
			t.Fatalf("empty/null $map wildcard mismatch on %s: %s err=%v", emptyPayload, string(resEmpty.Dispatches[0].Body), err)
		}
		resSplitEmpty, err := progSplit.Evaluate(pipeline.EvalInput{Payload: emptyPayload})
		if err != nil || len(resSplitEmpty.Dispatches) != 0 {
			t.Fatalf("empty/null split wildcard expected 0 dispatches on %s, got %d err=%v", emptyPayload, len(resSplitEmpty.Dispatches), err)
		}
	}
}

func TestYAMLIndentlessSeqFlowListsAndStrictConfigValidation(t *testing.T) {
	// 1. Indentless sequences and unquoted/single-quoted flow lists parse cleanly.
	specYAML := `
rules:
- id: r1
  when:
    path: $.code
    op: in
    values: [EA, 'CS']
  outputs:
  - id: o1
    format: json
    template:
      code: "${$.code}"
`
	prog, err := pipeline.Compile([]byte(specYAML), pipeline.DefaultLimits())
	if err != nil {
		t.Fatalf("indentless YAML + flow list failed Compile: %v", err)
	}
	res, err := prog.Evaluate(pipeline.EvalInput{Payload: []byte(`{"code":"EA"}`)})
	if err != nil || !res.Matched || string(res.Dispatches[0].Body) != `{"code":"EA"}` {
		t.Fatalf("unexpected indentless YAML eval result: res=%+v err=%v", res, err)
	}

	// 2. Misplaced/unknown/wrong-typed config fields and case-colliding/reserved headers fail Compile.
	invalidConfigs := []string{
		`{"outputs":[{"format":"json","split":"$.a[*]","template":{"ok":true}}]}`,
		`{"outputs":[{"format":"xml","root":"Order","template":{"ok":true}}]}`,
		`{"rules":[{"id":"r1","enabled":"false","outputs":[{"format":"json","template":{"ok":true}}]}]}`,
		`{"outputs":[{"format":"json","pretty":"yes","template":{"ok":true}}]}`,
		`{"outputs":[{"format":"csv","include_header":"no","columns":[{"name":"a","expr":"1"}]}]}`,
		`{"outputs":[{"format":"json","headers":{"X-Key":"1","x-key":"2"},"template":{"ok":true}}]}`,
		`{"outputs":[{"format":"json","headers":{"Content-Type":"text/plain"},"template":{"ok":true}}]}`,
		`{"outputs":[{"format":"json","headers":{"User-Agent":"spoof"},"template":{"ok":true}}]}`,
		`{"outputs":[{"format":"json","headers":{"X-MapHook-Foo":"bar"},"template":{"ok":true}}]}`,
	}
	for i, raw := range invalidConfigs {
		if _, err := pipeline.Compile([]byte(raw), pipeline.DefaultLimits()); err == nil {
			t.Fatalf("invalid config #%d unexpectedly compiled: %s", i, raw)
		}
	}
}

func TestDecimalMaxLenAndUnixMsOverflow(t *testing.T) {
	// int(1e100) and dec_add(1e100, 0.5) must return ErrNumberTooLarge instead of >64-char KindNumber.
	for _, rawExpr := range []string{
		`${int(1e100)}`,
		`${dec_add(1e100, 0.5)}`,
	} {
		specBytes, _ := json.Marshal(map[string]any{
			"outputs": []map[string]any{{"format": "json", "template": map[string]any{"v": rawExpr}}},
		})
		prog, err := pipeline.Compile(specBytes, pipeline.DefaultLimits())
		if err != nil {
			t.Fatalf("Compile %s: %v", rawExpr, err)
		}
		if _, err := prog.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); !errors.Is(err, decimal.ErrNumberTooLarge) {
			t.Fatalf("expected ErrNumberTooLarge for %s, got %v", rawExpr, err)
		}
	}

	// UNIX -> UNIX_MS must reject seconds that overflow int64 milliseconds.
	dateProg, err := pipeline.Compile([]byte(`{"outputs":[{"format":"json","template":{"ts":"${date_fmt('99999999999999999', 'UNIX', 'UNIX_MS')}"}}]}`), pipeline.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dateProg.Evaluate(pipeline.EvalInput{Payload: []byte(`{}`)}); err == nil {
		t.Fatalf("expected UNIX_MS int64 overflow error, got nil")
	}
}
