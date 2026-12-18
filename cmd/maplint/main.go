package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/pipeline"
	"github.com/dnoe/maplint/pkg/spec"
)

var (
	Version = "dev"
	Commit  = "none"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "eval":
		return runEval(args[1:], stdin, stdout, stderr)
	case "test":
		return runTest(args[1:], stdout, stderr)
	case "mcp":
		if err := serveMCP(stdin, stdout); err != nil {
			fmt.Fprintf(stderr, "maplint mcp error: %v\n", err)
			return 1
		}
		return 0
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "maplint v%s\n", Version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `maplint v%s — Zero-Float Webhook Mapping, Splitting & Multi-Format Renderer CLI

Usage:
  maplint validate <program.json|yaml>
  maplint eval     --map <program.json|yaml> [--in <payload.json>] [--dicts <shared.json>] [--header K:V] [--headers JSON] [--raw]
  maplint test     <suite.json|yaml>
  maplint mcp
  maplint version
`, Version)
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	requireTarget := fs.Bool("require-target-url", false, "require target_url on every output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: maplint validate [--require-target-url] <program.json|yaml>")
		return 2
	}
	raw, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "read %s: %v\n", fs.Arg(0), err)
		return 1
	}
	lim := pipeline.DefaultLimits()
	lim.RequireTargetURL = *requireTarget
	prog, err := pipeline.Compile(raw, lim)
	if err != nil {
		fmt.Fprintf(stderr, "INVALID: %v\n", err)
		return 1
	}
	resp := map[string]any{
		"valid":              true,
		"rules":              len(prog.Rules),
		"total_outputs":      prog.TotalOutputs,
		"inline_map_tables":  len(prog.InlineMaps),
		"inline_map_entries": prog.InlineEntries,
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
	return 0
}

type headerListFlag []string

func (h *headerListFlag) String() string { return strings.Join(*h, ", ") }
func (h *headerListFlag) Set(v string) error {
	*h = append(*h, v)
	return nil
}

func runEval(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mapPath := fs.String("map", "", "path to mapping program (.json, .jsonc, or .yaml)")
	inPath := fs.String("in", "-", "path to input JSON event (or '-' for stdin)")
	dictsPath := fs.String("dicts", "", "optional path to simulated Tier 2 shared dictionaries JSON/YAML")
	headersJSON := fs.String("headers", "", "optional JSON object of simulated inbound HTTP headers")
	rawOut := fs.Bool("raw", false, "print only the first rendered dispatch body bytes")
	var headerFlags headerListFlag
	fs.Var(&headerFlags, "header", "simulated inbound HTTP header in 'Key: Value' form (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected positional argument(s): %s\n", strings.Join(fs.Args(), " "))
		fmt.Fprintln(stderr, "usage: maplint eval --map <program.json|yaml> [--in <event.json>] [--dicts <dicts.json>] [--header K:V] [--headers JSON] [--raw]")
		return 2
	}
	if *mapPath == "" {
		fmt.Fprintln(stderr, "usage: maplint eval --map <program.json|yaml> [--in <event.json>] [--dicts <dicts.json>] [--header K:V] [--headers JSON] [--raw]")
		return 2
	}
	progBytes, err := os.ReadFile(*mapPath)
	if err != nil {
		fmt.Fprintf(stderr, "read map: %v\n", err)
		return 1
	}
	prog, err := pipeline.Compile(progBytes, pipeline.DefaultLimits())
	if err != nil {
		fmt.Fprintf(stderr, "compile map: %v\n", err)
		return 1
	}

	const maxInputBytes = 4 << 20
	var payload []byte
	if *inPath == "" || *inPath == "-" {
		payload, err = io.ReadAll(io.LimitReader(stdin, maxInputBytes+1))
		if err == nil && len(payload) > maxInputBytes {
			fmt.Fprintf(stderr, "read input: stdin exceeds %d bytes limit\n", maxInputBytes)
			return 1
		}
	} else {
		f, openErr := os.Open(*inPath)
		if openErr != nil {
			fmt.Fprintf(stderr, "read input: %v\n", openErr)
			return 1
		}
		payload, err = io.ReadAll(io.LimitReader(f, maxInputBytes+1))
		_ = f.Close()
		if err == nil && len(payload) > maxInputBytes {
			fmt.Fprintf(stderr, "read input: file exceeds %d bytes limit\n", maxInputBytes)
			return 1
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "read input: %v\n", err)
		return 1
	}

	hdrs := make(http.Header)
	if strings.TrimSpace(*headersJSON) != "" {
		var hm map[string]string
		if err := json.Unmarshal([]byte(*headersJSON), &hm); err != nil {
			fmt.Fprintf(stderr, "parse --headers: %v\n", err)
			return 2
		}
		for k, v := range hm {
			hdrs.Set(k, v)
		}
	}
	for _, hf := range headerFlags {
		idx := strings.IndexByte(hf, ':')
		if idx <= 0 {
			fmt.Fprintf(stderr, "invalid --header %q (expected Key:Value)\n", hf)
			return 2
		}
		hdrs.Set(strings.TrimSpace(hf[:idx]), strings.TrimSpace(hf[idx+1:]))
	}

	var shared map[string]dict.Table
	if *dictsPath != "" {
		dictRaw, err := os.ReadFile(*dictsPath)
		if err != nil {
			fmt.Fprintf(stderr, "read dicts: %v\n", err)
			return 1
		}
		shared, err = parseSharedDictsFile(dictRaw)
		if err != nil {
			fmt.Fprintf(stderr, "parse dicts: %v\n", err)
			return 1
		}
	}

	res, err := prog.Evaluate(pipeline.EvalInput{
		Payload:     payload,
		Headers:     hdrs,
		SharedDicts: shared,
		IncludeBody: true,
	})
	if err != nil {
		fmt.Fprintf(stderr, "evaluate error: %v\n", err)
		return 1
	}
	if *rawOut {
		if len(res.Dispatches) == 0 {
			return 0
		}
		_, _ = stdout.Write(res.Dispatches[0].Body)
		if len(res.Dispatches[0].Body) > 0 && res.Dispatches[0].Body[len(res.Dispatches[0].Body)-1] != '\n' {
			_, _ = stdout.Write([]byte("\n"))
		}
		return 0
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(res)
	return 0
}

func parseSharedDictsFile(raw []byte) (map[string]dict.Table, error) {
	norm, err := spec.NormalizeToJSON(raw)
	if err != nil {
		return nil, err
	}
	val, err := ir.DecodeJSON(norm)
	if err != nil {
		return nil, err
	}
	tbls, _, err := dict.ParseInlineMaps(val, 100000)
	return tbls, err
}

// runTest executes a golden fixture test suite (.json/.jsonc/.yaml) containing:
// { "program": {...}, "dictionaries": {...}, "cases": [ { "name": "...", "input": {...}, "expect_matched": true, "expect_body": "...", "expect_json": {...}, "expect_headers": {...}, "expect_outputs": [...], "expect_error": "..." } ] }
func runTest(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: maplint test <suite.json|yaml>")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: maplint test <suite.json|yaml>")
		return 2
	}
	raw, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "read suite: %v\n", err)
		return 1
	}
	norm, err := spec.NormalizeToJSON(raw)
	if err != nil {
		fmt.Fprintf(stderr, "parse suite: %v\n", err)
		return 1
	}
	root, err := ir.DecodeJSON(norm)
	if err != nil || root.Kind != ir.KindObject {
		fmt.Fprintf(stderr, "invalid suite document: %v\n", err)
		return 1
	}
	for _, f := range root.Fields {
		switch f.Key {
		case "program", "dictionaries", "cases":
		default:
			fmt.Fprintf(stderr, "invalid suite: unknown top-level key %q\n", f.Key)
			return 1
		}
	}
	progVal, ok := root.Get("program")
	if !ok {
		fmt.Fprintln(stderr, "suite missing 'program' field")
		return 1
	}
	progJSON, _ := ir.EncodeJSON(progVal, false)
	prog, err := pipeline.Compile(progJSON, pipeline.DefaultLimits())
	if err != nil {
		fmt.Fprintf(stderr, "compile suite program: %v\n", err)
		return 1
	}

	var shared map[string]dict.Table
	if dictsVal, ok := root.Get("dictionaries"); ok && dictsVal.Kind != ir.KindNull {
		if dictsVal.Kind != ir.KindObject {
			fmt.Fprintln(stderr, "suite 'dictionaries' must be an object")
			return 1
		}
		shared, _, err = dict.ParseInlineMaps(dictsVal, 100000)
		if err != nil {
			fmt.Fprintf(stderr, "suite dictionaries: %v\n", err)
			return 1
		}
	}

	casesVal, ok := root.Get("cases")
	if !ok || casesVal.Kind != ir.KindArray || len(casesVal.Arr) == 0 {
		fmt.Fprintln(stderr, "suite requires non-empty 'cases' array")
		return 1
	}

	passed := 0
	failed := 0
	for idx, c := range casesVal.Arr {
		name := fmt.Sprintf("case_%d", idx+1)
		if nv, ok := c.Get("name"); ok && nv.Kind == ir.KindString && nv.Str != "" {
			name = nv.Str
		}
		if err := executeSuiteCase(prog, shared, c); err != nil {
			failed++
			fmt.Fprintf(stderr, "FAIL %s: %v\n", name, err)
		} else {
			passed++
			fmt.Fprintf(stdout, "PASS %s\n", name)
		}
	}
	fmt.Fprintf(stdout, "\n%d passed, %d failed\n", passed, failed)
	if failed > 0 {
		return 1
	}
	return 0
}

func executeSuiteCase(prog *pipeline.CompiledProgram, shared map[string]dict.Table, c ir.Value) error {
	if c.Kind != ir.KindObject {
		return errors.New("case must be an object")
	}
	for _, f := range c.Fields {
		switch f.Key {
		case "name", "input", "headers", "expect_error", "expect_matched", "expect_dispatches", "expect_json", "expect_body", "expect_headers", "expect_outputs":
		default:
			return fmt.Errorf("unknown case key %q", f.Key)
		}
	}
	inVal, ok := c.Get("input")
	if !ok {
		return errors.New("case missing 'input'")
	}
	var payload []byte
	if inVal.Kind == ir.KindString {
		payload = []byte(inVal.Str)
	} else {
		var err error
		payload, err = ir.EncodeJSON(inVal, false)
		if err != nil {
			return err
		}
	}

	hdrs := make(http.Header)
	if hv, ok := c.Get("headers"); ok && hv.Kind != ir.KindNull {
		if hv.Kind != ir.KindObject {
			return errors.New("'headers' must be an object")
		}
		for _, f := range hv.Fields {
			s, err := f.Val.ScalarString()
			if err != nil {
				return fmt.Errorf("header %q: %w", f.Key, err)
			}
			hdrs.Set(f.Key, s)
		}
	}

	res, evalErr := prog.Evaluate(pipeline.EvalInput{
		Payload:     payload,
		Headers:     hdrs,
		SharedDicts: shared,
		IncludeBody: true,
	})

	if expErrVal, hasExpErr := c.Get("expect_error"); hasExpErr {
		if expErrVal.Kind != ir.KindString || expErrVal.Str == "" {
			return errors.New("'expect_error' must be a non-empty string")
		}
		if evalErr == nil {
			return fmt.Errorf("expected error containing %q, got nil", expErrVal.Str)
		}
		if !strings.Contains(evalErr.Error(), expErrVal.Str) {
			return fmt.Errorf("expected error containing %q, got %q", expErrVal.Str, evalErr.Error())
		}
		return nil
	}
	if evalErr != nil {
		return fmt.Errorf("unexpected evaluation error: %v", evalErr)
	}

	if expMatched, ok := c.Get("expect_matched"); ok {
		if expMatched.Kind != ir.KindBool {
			return errors.New("'expect_matched' must be a boolean")
		}
		if res.Matched != expMatched.Bool {
			return fmt.Errorf("expected matched=%v, got %v", expMatched.Bool, res.Matched)
		}
	}
	if expDispatches, ok := c.Get("expect_dispatches"); ok {
		if expDispatches.Kind != ir.KindNumber {
			return errors.New("'expect_dispatches' must be an integer number")
		}
		if fmt.Sprintf("%d", len(res.Dispatches)) != expDispatches.Num.String() {
			return fmt.Errorf("expected %s dispatches, got %d", expDispatches.Num.String(), len(res.Dispatches))
		}
	}
	if expJSON, ok := c.Get("expect_json"); ok {
		if len(res.Dispatches) == 0 {
			return errors.New("expected dispatch output for expect_json, got 0 dispatches")
		}
		actualVal, err := ir.DecodeJSON(res.Dispatches[0].Body)
		if err != nil {
			return fmt.Errorf("decode actual JSON dispatch: %v", err)
		}
		if !ir.Equal(actualVal, expJSON) {
			expBytes, _ := ir.EncodeJSON(expJSON, false)
			return fmt.Errorf("JSON mismatch:\n  want: %s\n  got:  %s", string(expBytes), string(bytes.TrimSpace(res.Dispatches[0].Body)))
		}
	}
	if expBody, ok := c.Get("expect_body"); ok {
		if expBody.Kind != ir.KindString {
			return errors.New("'expect_body' must be a string")
		}
		if len(res.Dispatches) == 0 {
			return errors.New("expected dispatch output for expect_body, got 0 dispatches")
		}
		if string(res.Dispatches[0].Body) != expBody.Str {
			return fmt.Errorf("body mismatch:\n  want: %q\n  got:  %q", expBody.Str, string(res.Dispatches[0].Body))
		}
	}
	if expHdrs, ok := c.Get("expect_headers"); ok {
		if expHdrs.Kind != ir.KindObject {
			return errors.New("'expect_headers' must be an object")
		}
		if len(res.Dispatches) == 0 {
			return errors.New("expected dispatch output for expect_headers, got 0 dispatches")
		}
		if err := assertDispatchHeaders(res.Dispatches[0].Headers, expHdrs); err != nil {
			return err
		}
	}
	if expOuts, ok := c.Get("expect_outputs"); ok {
		if expOuts.Kind != ir.KindArray {
			return errors.New("'expect_outputs' must be an array")
		}
		if len(expOuts.Arr) != len(res.Dispatches) {
			return fmt.Errorf("expect_outputs length %d != actual dispatches %d", len(expOuts.Arr), len(res.Dispatches))
		}
		for i, eo := range expOuts.Arr {
			if eo.Kind != ir.KindObject {
				return fmt.Errorf("expect_outputs[%d] must be an object", i)
			}
			for _, f := range eo.Fields {
				switch f.Key {
				case "body", "json", "headers", "format", "mode":
				default:
					return fmt.Errorf("expect_outputs[%d] unknown key %q", i, f.Key)
				}
			}
			d := res.Dispatches[i]
			if fv, hasF := eo.Get("format"); hasF {
				if fv.Kind != ir.KindString || fv.Str != d.Format {
					return fmt.Errorf("dispatch[%d] format=%q want %q", i, d.Format, fv.Str)
				}
			}
			if mv, hasM := eo.Get("mode"); hasM {
				if mv.Kind != ir.KindString || mv.Str != d.Mode {
					return fmt.Errorf("dispatch[%d] mode=%q want %q", i, d.Mode, mv.Str)
				}
			}
			if bv, hasB := eo.Get("body"); hasB {
				if bv.Kind != ir.KindString {
					return fmt.Errorf("expect_outputs[%d].body must be a string", i)
				}
				if string(d.Body) != bv.Str {
					return fmt.Errorf("dispatch[%d] body mismatch:\n  want: %q\n  got:  %q", i, bv.Str, string(d.Body))
				}
			}
			if jv, hasJ := eo.Get("json"); hasJ {
				actualVal, err := ir.DecodeJSON(d.Body)
				if err != nil {
					return fmt.Errorf("dispatch[%d] decode JSON: %v", i, err)
				}
				if !ir.Equal(actualVal, jv) {
					expBytes, _ := ir.EncodeJSON(jv, false)
					return fmt.Errorf("dispatch[%d] JSON mismatch:\n  want: %s\n  got:  %s", i, string(expBytes), string(bytes.TrimSpace(d.Body)))
				}
			}
			if hv, hasH := eo.Get("headers"); hasH {
				if hv.Kind != ir.KindObject {
					return fmt.Errorf("expect_outputs[%d].headers must be an object", i)
				}
				if err := assertDispatchHeaders(d.Headers, hv); err != nil {
					return fmt.Errorf("dispatch[%d]: %w", i, err)
				}
			}
		}
	}
	return nil
}

func assertDispatchHeaders(actual map[string]string, expected ir.Value) error {
	for _, f := range expected.Fields {
		want, err := f.Val.ScalarString()
		if err != nil {
			return fmt.Errorf("expected header %q: %w", f.Key, err)
		}
		got, exists := actual[f.Key]
		if !exists {
			return fmt.Errorf("missing expected header %q", f.Key)
		}
		if got != want {
			return fmt.Errorf("header %q=%q want %q", f.Key, got, want)
		}
	}
	return nil
}
