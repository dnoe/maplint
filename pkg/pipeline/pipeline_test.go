package pipeline_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/dnoe/maplint/pkg/dict"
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
