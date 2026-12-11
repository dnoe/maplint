package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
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
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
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
		if len(req.ID) == 0 {
			continue // notification
		}
		resp := handleMCPRequest(req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func handleMCPRequest(req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "maplint",
					"version": Version,
				},
			},
		}
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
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
							},
							"required": []string{"program", "payload"},
						},
					},
				},
			},
		}
	case "tools/call":
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid tool arguments"}}
		}
		text, isErr := dispatchMCPTool(params.Name, params.Arguments)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"isError": isErr,
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
			},
		}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func dispatchMCPTool(name string, args map[string]string) (string, bool) {
	switch name {
	case "maplint_validate":
		prog, err := pipeline.Compile([]byte(args["program"]), pipeline.DefaultLimits())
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
		prog, err := pipeline.Compile([]byte(args["program"]), pipeline.DefaultLimits())
		if err != nil {
			return fmt.Sprintf("COMPILE_ERROR: %v", err), true
		}
		var shared map[string]dict.Table
		if strings.TrimSpace(args["dictionaries"]) != "" {
			shared, err = parseSharedDictsFile([]byte(args["dictionaries"]))
			if err != nil {
				return fmt.Sprintf("DICT_ERROR: %v", err), true
			}
		}
		res, err := prog.Evaluate(pipeline.EvalInput{
			Payload:     []byte(args["payload"]),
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
