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
  maplint eval     --map <program.json|yaml> [--in <payload.json>] [--dicts <shared.json>] [--raw]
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

func runEval(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mapPath := fs.String("map", "", "path to mapping program (.json, .jsonc, or .yaml)")
	inPath := fs.String("in", "-", "path to input JSON event (or '-' for stdin)")
	dictsPath := fs.String("dicts", "", "optional path to simulated Tier 2 shared dictionaries JSON/YAML")
	rawOut := fs.Bool("raw", false, "print only the first rendered dispatch body bytes")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *mapPath == "" {
		fmt.Fprintln(stderr, "usage: maplint eval --map <program.json|yaml> [--in <event.json>] [--dicts <dicts.json>] [--raw]")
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

	var payload []byte
	if *inPath == "" || *inPath == "-" {
		const maxStdinBytes = 4 << 20
		payload, err = io.ReadAll(io.LimitReader(stdin, maxStdinBytes+1))
		if err == nil && len(payload) > maxStdinBytes {
			fmt.Fprintf(stderr, "read input: stdin exceeds %d bytes limit\n", maxStdinBytes)
			return 1
		}
	} else {
		payload, err = os.ReadFile(*inPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "read input: %v\n", err)
		return 1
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
// { "program": {...}, "dictionaries": {...}, "cases": [ { "name": "...", "input": {...}, "expect_matched": true, "expect_body": "...", "expect_json": {...}, "expect_error": "..." } ] }
func runTest(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: maplint test <suite.json|yaml>")
		return 2
	}
	raw, err := os.ReadFile(args[0])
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
	if dictsVal, ok := root.Get("dictionaries"); ok && dictsVal.Kind == ir.KindObject {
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
	if hv, ok := c.Get("headers"); ok && hv.Kind == ir.KindObject {
		for _, f := range hv.Fields {
			s, _ := f.Val.ScalarString()
			hdrs.Set(f.Key, s)
		}
	}

	res, evalErr := prog.Evaluate(pipeline.EvalInput{
		Payload:     payload,
		Headers:     hdrs,
		SharedDicts: shared,
		IncludeBody: true,
	})

	if expErrVal, hasExpErr := c.Get("expect_error"); hasExpErr && expErrVal.Kind == ir.KindString && expErrVal.Str != "" {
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

	if expMatched, ok := c.Get("expect_matched"); ok && expMatched.Kind == ir.KindBool {
		if res.Matched != expMatched.Bool {
			return fmt.Errorf("expected matched=%v, got %v", expMatched.Bool, res.Matched)
		}
	}
	if expDispatches, ok := c.Get("expect_dispatches"); ok && expDispatches.Kind == ir.KindNumber {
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
	if expBody, ok := c.Get("expect_body"); ok && expBody.Kind == ir.KindString {
		if len(res.Dispatches) == 0 {
			return errors.New("expected dispatch output for expect_body, got 0 dispatches")
		}
		if string(res.Dispatches[0].Body) != expBody.Str {
			return fmt.Errorf("body mismatch:\n  want: %q\n  got:  %q", expBody.Str, string(res.Dispatches[0].Body))
		}
	}
	return nil
}
