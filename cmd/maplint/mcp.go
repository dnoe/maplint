package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/pipeline"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func newMCPResult(id json.RawMessage, res any) rpcResponse {
	raw, _ := json.Marshal(res)
	if len(raw) == 0 {
		raw = []byte("null")
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  json.RawMessage(raw),
	}
}

func serveMCP(r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}
		idTrimmed := bytes.TrimSpace(req.ID)
		if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
			respID := json.RawMessage("null")
			if isValidRPCID(idTrimmed) {
				respID = idTrimmed
			}
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      respID,
				Error:   &rpcError{Code: -32600, Message: "invalid request"},
			})
			continue
		}
		if len(idTrimmed) == 0 {
			continue // absent id = notification
		}
		if bytes.Equal(idTrimmed, []byte("null")) || !isValidRPCID(idTrimmed) {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: "invalid request: id must be string or number"},
			})
			continue
		}
		resp := handleMCPRequest(req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func isValidRPCID(raw []byte) bool {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false
	}
	if raw[0] == '"' {
		var s string
		return json.Unmarshal(raw, &s) == nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if _, ok := tok.(json.Number); !ok {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	return true
}

func handleMCPRequest(req rpcRequest) rpcResponse {
	switch req.Method {
	case "ping":
		return newMCPResult(req.ID, map[string]any{})
	case "initialize":
		return newMCPResult(req.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "maplint",
				"version": Version,
			},
		})
	case "tools/list":
		return newMCPResult(req.ID, map[string]any{
			"tools": []map[string]any{
				{
					"name":        "maplint_validate",
					"description": "Validate a MapHook output-shaped mapping program (JSON, JSONC, or YAML) with zero-float decimal checks.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"program": map[string]any{"type": "string", "description": "Mapping program in JSON, JSONC, or YAML"},
						},
						"required": []string{"program"},
					},
				},
				{
					"name":        "maplint_eval",
					"description": "Evaluate a MapHook mapping program against a sample JSON webhook payload and optional shared dictionaries.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"program":      map[string]any{"type": "string", "description": "Mapping program in JSON, JSONC, or YAML"},
							"payload":      map[string]any{"type": "string", "description": "Sample input JSON payload"},
							"dictionaries": map[string]any{"type": "string", "description": "Optional shared dictionaries JSON/YAML"},
							"headers":      map[string]any{"type": "object", "description": "Optional simulated inbound HTTP headers map"},
						},
						"required": []string{"program", "payload"},
					},
				},
			},
		})
	case "tools/call":
		var params struct {
			Name      string                     `json:"name"`
			Arguments map[string]json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid tool arguments"}}
		}
		text, isErr := dispatchMCPTool(params.Name, params.Arguments)
		return newMCPResult(req.ID, map[string]any{
			"isError": isErr,
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		})
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func extractMCPArgBytes(args map[string]json.RawMessage, key string) ([]byte, bool, error) {
	raw, ok := args[key]
	if !ok {
		return nil, false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, true, err
		}
		return []byte(s), true, nil
	}
	return trimmed, true, nil
}

func dispatchMCPTool(name string, args map[string]json.RawMessage) (string, bool) {
	switch name {
	case "maplint_validate":
		progBytes, _, err := extractMCPArgBytes(args, "program")
		if err != nil {
			return fmt.Sprintf("INVALID: decode program: %v", err), true
		}
		prog, err := pipeline.Compile(progBytes, pipeline.DefaultLimits())
		if err != nil {
			return fmt.Sprintf("INVALID: %v", err), true
		}
		out, _ := json.MarshalIndent(map[string]any{
			"valid":              true,
			"rules":              len(prog.Rules),
			"total_outputs":      prog.TotalOutputs,
			"inline_map_tables":  len(prog.InlineMaps),
			"inline_map_entries": prog.InlineEntries,
		}, "", "  ")
		return string(out), false
	case "maplint_eval":
		progBytes, _, err := extractMCPArgBytes(args, "program")
		if err != nil {
			return fmt.Sprintf("COMPILE_ERROR: decode program: %v", err), true
		}
		prog, err := pipeline.Compile(progBytes, pipeline.DefaultLimits())
		if err != nil {
			return fmt.Sprintf("COMPILE_ERROR: %v", err), true
		}
		var shared map[string]dict.Table
		if dictBytes, hasDicts, err := extractMCPArgBytes(args, "dictionaries"); err != nil {
			return fmt.Sprintf("DICT_ERROR: decode dictionaries: %v", err), true
		} else if hasDicts && len(bytes.TrimSpace(dictBytes)) > 0 {
			shared, err = parseSharedDictsFile(dictBytes)
			if err != nil {
				return fmt.Sprintf("DICT_ERROR: %v", err), true
			}
		}
		hdrs := make(http.Header)
		if hdrBytes, hasHdrs, err := extractMCPArgBytes(args, "headers"); err != nil {
			return fmt.Sprintf("EVAL_ERROR: decode headers: %v", err), true
		} else if hasHdrs && len(bytes.TrimSpace(hdrBytes)) > 0 {
			var hm map[string]string
			if err := json.Unmarshal(hdrBytes, &hm); err != nil {
				return fmt.Sprintf("EVAL_ERROR: invalid headers object: %v", err), true
			}
			for k, v := range hm {
				hdrs.Set(k, v)
			}
		}
		payloadBytes, _, err := extractMCPArgBytes(args, "payload")
		if err != nil {
			return fmt.Sprintf("EVAL_ERROR: decode payload: %v", err), true
		}
		res, err := prog.Evaluate(pipeline.EvalInput{
			Payload:     payloadBytes,
			Headers:     hdrs,
			SharedDicts: shared,
			IncludeBody: true,
		})
		if err != nil {
			return fmt.Sprintf("EVAL_ERROR: %v", err), true
		}
		out, _ := json.MarshalIndent(res, "", "  ")
		return string(out), false
	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}
