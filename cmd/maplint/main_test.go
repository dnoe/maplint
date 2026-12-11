package main

import (
	"bytes"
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

	// Test MCP stdio server initialize + tools/call
	mcpIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"maplint_eval","arguments":{"program":"{\"outputs\":[{\"format\":\"json\",\"template\":{\"c\":\"${dec_to_cents($.v)}\"}}]}","payload":"{\"v\":\"12.34\"}"}}}`,
	}, "\n") + "\n"
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"mcp"}, strings.NewReader(mcpIn), &out, &errBuf); code != 0 {
		t.Fatalf("mcp failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `1234`) {
		t.Fatalf("unexpected mcp output: %s", out.String())
	}
}
