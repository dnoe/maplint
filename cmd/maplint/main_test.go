package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIValidateEvalTestAndMCP(t *testing.T) {
	dir := t.TempDir()
	mapFile := filepath.Join(dir, "map.yaml")
	inFile := filepath.Join(dir, "in.json")
	suiteFile := filepath.Join(dir, "suite.json")

	err := os.WriteFile(mapFile, []byte(`
maps:
  uom:
    EA: EACH
outputs:
  - format: json
    template:
      id: "PO-${$.id}"
      uom: "${lookup_pass('uom', $.uom)}"
      cents: "${dec_to_cents($.amount)}"
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inFile, []byte(`{"id":"42","uom":"EA","amount":"19.99"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(suiteFile, []byte(`{
		"program": {
			"maps": {"uom": {"EA": "EACH"}},
			"outputs": [{
				"format": "json",
				"template": {"id": "PO-${$.id}", "uom": "${lookup('uom', $.uom)}", "cents": "${dec_to_cents($.amount)}"}
			}]
		},
		"cases": [
			{
				"name": "happy_path",
				"input": {"id": "42", "uom": "EA", "amount": "19.99"},
				"expect_json": {"id": "PO-42", "uom": "EACH", "cents": 1999}
			},
			{
				"name": "strict_unmapped_uom",
				"input": {"id": "43", "uom": "PALLET", "amount": "10.00"},
				"expect_error": "unmapped crosswalk key"
			}
		]
	}`), 0600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"validate", mapFile}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("validate failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"valid": true`) {
		t.Fatalf("unexpected validate output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"eval", "--map", mapFile, "--in", inFile, "--raw"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("eval failed (%d): %s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != `{"id":"PO-42","uom":"EACH","cents":1999}` {
		t.Fatalf("unexpected eval output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"test", suiteFile}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("suite test failed (%d): stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "2 passed, 0 failed") {
		t.Fatalf("unexpected suite output: %s", out.String())
	}

	// Test MCP stdio server initialize + ping + native JSON args + JSON-RPC 2.0 validation
	mcpIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"1.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":""}`,
		`{not valid json`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"maplint_eval","arguments":{"program":{"outputs":[{"format":"json","template":{"c":"${dec_to_cents($.v)}","u":"${lookup('uom', $.u)}"}}]},"payload":{"v":"12.34","u":"EA"},"dictionaries":{"uom":{"EA":"EACH"}}}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"maplint_eval","arguments":{"program":"{\"outputs\":[{\"format\":\"json\",\"template\":{\"c\":\"${dec_to_cents($.v)}\"}}]}","payload":"{\"v\":\"12.34\"}"}}}`,
	}, "\n") + "\n"
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"mcp"}, strings.NewReader(mcpIn), &out, &errBuf); code != 0 {
		t.Fatalf("mcp failed (%d): %s", code, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 9 input lines minus 1 notification = 8 responses
	if len(lines) != 8 {
		t.Fatalf("expected 8 MCP responses (skipping notification), got %d:\n%s", len(lines), out.String())
	}

	// Response 0: initialize checks serverInfo version matches Version
	wantVer := fmt.Sprintf(`"version":%q`, Version)
	if !strings.Contains(lines[0], wantVer) {
		t.Fatalf("expected serverInfo %s, got %s", wantVer, lines[0])
	}
	// Response 1: ping returns non-omitted "result":{}
	if !strings.Contains(lines[1], `"result":{}`) {
		t.Fatalf("expected ping response to include \"result\":{}, got %s", lines[1])
	}
	// Response 2: explicit "id":null rejected with -32600
	if !strings.Contains(lines[2], `"id":null`) || !strings.Contains(lines[2], `-32600`) {
		t.Fatalf("expected -32600 for explicit id:null, got %s", lines[2])
	}
	// Response 3 & 4: invalid jsonrpc / empty method -> -32600
	if !strings.Contains(lines[3], `-32600`) || !strings.Contains(lines[4], `-32600`) {
		t.Fatalf("expected -32600 for invalid jsonrpc/method, got %s and %s", lines[3], lines[4])
	}
	// Response 5: parse error emits "id":null and -32700
	if !strings.Contains(lines[5], `"id":null`) || !strings.Contains(lines[5], `-32700`) {
		t.Fatalf("expected -32700 with id:null on parse error, got %s", lines[5])
	}
	// Response 6: native JSON object arguments
	var resp5 struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[6]), &resp5); err != nil || resp5.Result.IsError || !strings.Contains(resp5.Result.Content[0].Text, "EACH") || !strings.Contains(resp5.Result.Content[0].Text, "1234") {
		t.Fatalf("unexpected native JSON tools/call response: %s (err=%v)", lines[6], err)
	}
	// Response 7: stringified JSON arguments
	if !strings.Contains(lines[7], `1234`) {
		t.Fatalf("unexpected stringified tools/call output: %s", lines[7])
	}
}
