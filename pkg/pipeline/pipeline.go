package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/expr"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
	"github.com/dnoe/maplint/pkg/match"
	"github.com/dnoe/maplint/pkg/render"
	"github.com/dnoe/maplint/pkg/spec"
)

const (
	ModePrimary = "primary"
	ModeTee     = "tee"

	MaxHeadersPerOutput            = 32
	MaxHeaderValueLen              = 4096
	MaxTotalHeaderBytesPerDispatch = 16384
)

var (
	ErrInvalidProgram = errors.New("invalid mapping program")
	ErrLimitExceeded  = errors.New("plan or safety limit exceeded")
)

// Limits enforces per-plan or safety quotas when compiling and executing a mapping Program.
type Limits struct {
	MaxProgramBytes       int
	MaxRules              int
	MaxOutputsPerRoute    int
	MaxSplitItems         int
	MaxInlineMapEntries   int
	MaxInlineMapBytes     int
	RequireTargetURL      bool
	MaxDispatchesPerEvent int
	MaxEvalNodes          int
	MaxTotalOutputBytes   int
	MaxDispatchBytes      int
}

func DefaultLimits() Limits {
	return Limits{
		MaxProgramBytes:       256 * 1024,
		MaxRules:              32,
		MaxOutputsPerRoute:    16,
		MaxSplitItems:         1000,
		MaxInlineMapEntries:   5000,
		MaxInlineMapBytes:     128 * 1024,
		RequireTargetURL:      false,
		MaxDispatchesPerEvent: 1000,
		MaxEvalNodes:          250000,
		MaxTotalOutputBytes:   8 << 20,
		MaxDispatchBytes:      1 << 20,
	}
}

type CompiledProgram struct {
	InlineMaps     map[string]dict.Table
	InlineEntries  int
	InlineBytes    int
	Rules          []CompiledRule
	TotalOutputs   int
	Limits         Limits
	NormalizedJSON []byte
}

type CompiledRule struct {
	ID       string
	Name     string
	Enabled  bool
	Stop     bool
	When     *match.CompiledExpr
	Split    *jsonpath.CompiledPath
	SplitVar string
	Outputs  []CompiledOutput
}

type CompiledOutput struct {
	ID            string
	Name          string
	Mode          string // "primary" | "tee"
	TargetURL     string
	SigningSecret string
	Headers       []compiledHeader
	Renderer      *render.CompiledRenderer
}

type compiledHeader struct {
	Name string
	Expr expr.CompiledString
}

type RuleTrace struct {
	RuleID     string `json:"rule_id"`
	RuleName   string `json:"rule_name"`
	Enabled    bool   `json:"enabled"`
	Matched    bool   `json:"matched"`
	SplitItems int    `json:"split_items"`
	Dispatches int    `json:"dispatches"`
}

type Dispatch struct {
	RuleID        string            `json:"rule_id"`
	RuleName      string            `json:"rule_name"`
	OutputID      string            `json:"output_id"`
	OutputName    string            `json:"output_name"`
	Mode          string            `json:"mode"`
	TargetURL     string            `json:"target_url,omitempty"`
	SigningSecret string            `json:"-"`
	Format        string            `json:"format"`
	ContentType   string            `json:"content_type"`
	Headers       map[string]string `json:"headers,omitempty"`
	Body          []byte            `json:"-"`
	BodyPreview   string            `json:"body,omitempty"`
	SplitIndex    int               `json:"split_index"`
}

type EvalInput struct {
	Ctx         context.Context
	Payload     []byte
	Headers     http.Header
	SharedDicts map[string]dict.Table
	IncludeBody bool
	Now         func() time.Time
}

type EvalResult struct {
	Matched      bool        `json:"matched"`
	SplitTotal   int         `json:"split_total"`
	PrimaryCount int         `json:"primary_count"`
	TeeCount     int         `json:"tee_count"`
	Dispatches   []Dispatch  `json:"dispatches"`
	Trace        []RuleTrace `json:"trace"`
}

// Compile validates and compiles a JSON, JSONC, or YAML mapping program against lim.
func Compile(raw []byte, lim Limits) (*CompiledProgram, error) {
	if lim.MaxProgramBytes <= 0 {
		lim = DefaultLimits()
	}
	if len(raw) > lim.MaxProgramBytes {
		return nil, fmt.Errorf("%w: program size %d exceeds %d bytes", ErrLimitExceeded, len(raw), lim.MaxProgramBytes)
	}
	normJSON, err := spec.NormalizeToJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidProgram, err)
	}
	root, err := ir.DecodeJSON(normJSON)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidProgram, err)
	}
	if root.Kind != ir.KindObject {
		return nil, fmt.Errorf("%w: program root must be an object", ErrInvalidProgram)
	}
	if _, hasRules := root.Get("rules"); hasRules {
		for _, f := range root.Fields {
			switch f.Key {
			case "maps", "rules":
			default:
				return nil, fmt.Errorf("%w: unknown program root key %q", ErrInvalidProgram, f.Key)
			}
		}
	} else {
		for _, f := range root.Fields {
			switch f.Key {
			case "maps", "id", "name", "enabled", "stop", "when", "split", "split_var", "outputs":
			default:
				return nil, fmt.Errorf("%w: unknown program root key %q", ErrInvalidProgram, f.Key)
			}
		}
	}

	prog := &CompiledProgram{
		Limits:         lim,
		NormalizedJSON: normJSON,
	}

	if mapsVal, hasMaps := root.Get("maps"); hasMaps && mapsVal.Kind != ir.KindNull {
		mapsBytes, _ := ir.EncodeJSON(mapsVal, false)
		prog.InlineBytes = len(mapsBytes)
		if lim.MaxInlineMapBytes > 0 && prog.InlineBytes > lim.MaxInlineMapBytes {
			return nil, fmt.Errorf("%w: inline maps size %d exceeds plan limit %d bytes", ErrLimitExceeded, prog.InlineBytes, lim.MaxInlineMapBytes)
		}
		inlineMaps, entries, err := dict.ParseInlineMaps(mapsVal, lim.MaxInlineMapEntries)
		if err != nil {
			return nil, err
		}
		prog.InlineMaps = inlineMaps
		prog.InlineEntries = entries
	}

	// Accept either `rules: [...]` or shorthand single-rule fields (`when`, `split`, `outputs` at root).
	var rulesArr []ir.Value
	if rv, hasRules := root.Get("rules"); hasRules {
		if rv.Kind != ir.KindArray || len(rv.Arr) == 0 {
			return nil, fmt.Errorf("%w: 'rules' must be a non-empty array", ErrInvalidProgram)
		}
		rulesArr = rv.Arr
	} else if _, hasOutputs := root.Get("outputs"); hasOutputs {
		rulesArr = []ir.Value{root}
	} else {
		return nil, fmt.Errorf("%w: program must define 'rules' (or root 'outputs')", ErrInvalidProgram)
	}

	if lim.MaxRules > 0 && len(rulesArr) > lim.MaxRules {
		return nil, fmt.Errorf("%w: %d rules exceeds limit %d", ErrLimitExceeded, len(rulesArr), lim.MaxRules)
	}

	totalOutputs := 0
	compiledRules := make([]CompiledRule, 0, len(rulesArr))
	for i, rObj := range rulesArr {
		cr, err := compileRule(rObj, i, lim.RequireTargetURL)
		if err != nil {
			return nil, err
		}
		totalOutputs += len(cr.Outputs)
		if lim.MaxOutputsPerRoute > 0 && totalOutputs > lim.MaxOutputsPerRoute {
			return nil, fmt.Errorf("%w: total outputs %d exceeds plan limit %d", ErrLimitExceeded, totalOutputs, lim.MaxOutputsPerRoute)
		}
		compiledRules = append(compiledRules, cr)
	}

	prog.Rules = compiledRules
	prog.TotalOutputs = totalOutputs
	return prog, nil
}

func validateControlID(kind, id string) error {
	if len(id) > 128 {
		return fmt.Errorf("%w: %s exceeds 128 bytes", ErrInvalidProgram, kind)
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] == 0x7f {
			return fmt.Errorf("%w: %s contains disallowed control character", ErrInvalidProgram, kind)
		}
	}
	return nil
}

func compileRule(v ir.Value, idx int, requireTargetURL bool) (CompiledRule, error) {
	if v.Kind != ir.KindObject {
		return CompiledRule{}, fmt.Errorf("%w: rule[%d] must be an object", ErrInvalidProgram, idx)
	}
	for _, f := range v.Fields {
		switch f.Key {
		case "maps", "id", "name", "enabled", "stop", "when", "split", "split_var", "outputs":
		default:
			return CompiledRule{}, fmt.Errorf("%w: unknown rule key %q", ErrInvalidProgram, f.Key)
		}
	}
	id := fmt.Sprintf("rule_%d", idx+1)
	if idv, ok := v.Get("id"); ok && idv.Kind != ir.KindNull {
		if idv.Kind != ir.KindString {
			return CompiledRule{}, fmt.Errorf("%w: rule 'id' must be a string", ErrInvalidProgram)
		}
		if s := strings.TrimSpace(idv.Str); s != "" {
			if err := validateControlID("rule id", s); err != nil {
				return CompiledRule{}, err
			}
			id = s
		}
	}
	name := id
	if nv, ok := v.Get("name"); ok && nv.Kind != ir.KindNull {
		if nv.Kind != ir.KindString {
			return CompiledRule{}, fmt.Errorf("%w: rule %q 'name' must be a string", ErrInvalidProgram, id)
		}
		if s := strings.TrimSpace(nv.Str); s != "" {
			name = s
		}
	}
	enabled := true
	if ev, ok := v.Get("enabled"); ok {
		if ev.Kind != ir.KindBool {
			return CompiledRule{}, fmt.Errorf("%w: rule %q 'enabled' must be a boolean", ErrInvalidProgram, id)
		}
		enabled = ev.Bool
	}
	stop := false
	if sv, ok := v.Get("stop"); ok {
		if sv.Kind != ir.KindBool {
			return CompiledRule{}, fmt.Errorf("%w: rule %q 'stop' must be a boolean", ErrInvalidProgram, id)
		}
		stop = sv.Bool
	}

	var whenExpr *match.CompiledExpr
	if wv, ok := v.Get("when"); ok {
		var err error
		whenExpr, err = match.Compile(wv)
		if err != nil {
			return CompiledRule{}, fmt.Errorf("rule %q: %w", id, err)
		}
	} else {
		whenExpr = match.AlwaysTrue()
	}

	var splitPath *jsonpath.CompiledPath
	splitVar := "item"
	if spv, ok := v.Get("split"); ok && spv.Kind != ir.KindNull {
		if spv.Kind != ir.KindString || strings.TrimSpace(spv.Str) == "" {
			return CompiledRule{}, fmt.Errorf("%w: rule %q 'split' must be a JSONPath string", ErrInvalidProgram, id)
		}
		cp, err := jsonpath.Compile(spv.Str)
		if err != nil {
			return CompiledRule{}, fmt.Errorf("rule %q split: %w", id, err)
		}
		splitPath = &cp
	}
	if svv, ok := v.Get("split_var"); ok && svv.Kind != ir.KindNull {
		if svv.Kind != ir.KindString {
			return CompiledRule{}, fmt.Errorf("%w: rule %q 'split_var' must be a string", ErrInvalidProgram, id)
		}
		sv := strings.TrimSpace(svv.Str)
		if err := jsonpath.ValidateVarName(sv); err != nil {
			return CompiledRule{}, fmt.Errorf("%w: rule %q split_var: %v", ErrInvalidProgram, id, err)
		}
		splitVar = sv
	}

	outsVal, ok := v.Get("outputs")
	if !ok || outsVal.Kind != ir.KindArray || len(outsVal.Arr) == 0 {
		return CompiledRule{}, fmt.Errorf("%w: rule %q must define a non-empty 'outputs' array", ErrInvalidProgram, id)
	}
	outs := make([]CompiledOutput, 0, len(outsVal.Arr))
	for oi, oVal := range outsVal.Arr {
		co, err := compileOutput(oVal, id, oi, requireTargetURL)
		if err != nil {
			return CompiledRule{}, err
		}
		outs = append(outs, co)
	}

	return CompiledRule{
		ID:       id,
		Name:     name,
		Enabled:  enabled,
		Stop:     stop,
		When:     whenExpr,
		Split:    splitPath,
		SplitVar: splitVar,
		Outputs:  outs,
	}, nil
}

func compileOutput(v ir.Value, ruleID string, idx int, requireTargetURL bool) (CompiledOutput, error) {
	if v.Kind != ir.KindObject {
		return CompiledOutput{}, fmt.Errorf("%w: rule %q output[%d] must be an object", ErrInvalidProgram, ruleID, idx)
	}
	for _, f := range v.Fields {
		switch f.Key {
		case "id", "name", "mode", "target_url", "signing_secret", "headers",
			"format", "template", "pretty", "omit_nulls", "line_ending",
			"rows_from", "row_var", "row_filter",
			"columns", "header_columns", "trailer_columns", "delimiter", "include_header", "escape_formulas",
			"xml_root", "xml_item_tag", "xml_declaration", "content_type":
		default:
			return CompiledOutput{}, fmt.Errorf("%w: rule %q output[%d] unknown key %q", ErrInvalidProgram, ruleID, idx, f.Key)
		}
	}
	id := fmt.Sprintf("%s_out_%d", ruleID, idx+1)
	if idv, ok := v.Get("id"); ok && idv.Kind != ir.KindNull {
		if idv.Kind != ir.KindString {
			return CompiledOutput{}, fmt.Errorf("%w: rule %q output[%d] 'id' must be a string", ErrInvalidProgram, ruleID, idx)
		}
		if s := strings.TrimSpace(idv.Str); s != "" {
			if err := validateControlID("output id", s); err != nil {
				return CompiledOutput{}, err
			}
			id = s
		}
	}
	name := id
	if nv, ok := v.Get("name"); ok && nv.Kind != ir.KindNull {
		if nv.Kind != ir.KindString {
			return CompiledOutput{}, fmt.Errorf("%w: output %q 'name' must be a string", ErrInvalidProgram, id)
		}
		if s := strings.TrimSpace(nv.Str); s != "" {
			name = s
		}
	}
	mode := ModePrimary
	if mv, ok := v.Get("mode"); ok && mv.Kind != ir.KindNull {
		if mv.Kind != ir.KindString {
			return CompiledOutput{}, fmt.Errorf("%w: output %q 'mode' must be a string", ErrInvalidProgram, id)
		}
		if strings.TrimSpace(mv.Str) != "" {
			switch strings.ToLower(strings.TrimSpace(mv.Str)) {
			case ModePrimary:
				mode = ModePrimary
			case ModeTee, "shadow", "best_effort":
				mode = ModeTee
			default:
				return CompiledOutput{}, fmt.Errorf("%w: output %q mode must be 'primary' or 'tee'", ErrInvalidProgram, id)
			}
		}
	}

	targetURL := ""
	if tv, ok := v.Get("target_url"); ok && tv.Kind != ir.KindNull {
		if tv.Kind != ir.KindString {
			return CompiledOutput{}, fmt.Errorf("%w: output %q 'target_url' must be a string", ErrInvalidProgram, id)
		}
		targetURL = strings.TrimSpace(tv.Str)
	}
	if requireTargetURL && targetURL == "" {
		return CompiledOutput{}, fmt.Errorf("%w: output %q requires 'target_url'", ErrInvalidProgram, id)
	}

	signingSecret := ""
	if ssv, ok := v.Get("signing_secret"); ok && ssv.Kind != ir.KindNull {
		if ssv.Kind != ir.KindString {
			return CompiledOutput{}, fmt.Errorf("%w: output %q 'signing_secret' must be a string", ErrInvalidProgram, id)
		}
		signingSecret = strings.TrimSpace(ssv.Str)
	}

	var hdrs []compiledHeader
	if hv, ok := v.Get("headers"); ok && hv.Kind != ir.KindNull {
		if hv.Kind != ir.KindObject {
			return CompiledOutput{}, fmt.Errorf("%w: output %q 'headers' must be an object", ErrInvalidProgram, id)
		}
		if len(hv.Fields) > MaxHeadersPerOutput {
			return CompiledOutput{}, fmt.Errorf("%w: output %q defines %d headers (max %d)", ErrLimitExceeded, id, len(hv.Fields), MaxHeadersPerOutput)
		}
		seenHdr := make(map[string]string, len(hv.Fields))
		for _, hf := range hv.Fields {
			if err := validateHeaderName(hf.Key); err != nil {
				return CompiledOutput{}, fmt.Errorf("output %q header %q: %w", id, hf.Key, err)
			}
			low := strings.ToLower(hf.Key)
			if prev, dup := seenHdr[low]; dup {
				return CompiledOutput{}, fmt.Errorf("%w: output %q duplicate header %q (collides with %q)", ErrInvalidProgram, id, hf.Key, prev)
			}
			seenHdr[low] = hf.Key
			rawExpr, err := hf.Val.ScalarString()
			if err != nil {
				return CompiledOutput{}, err
			}
			cs, err := expr.CompileString(rawExpr)
			if err != nil {
				return CompiledOutput{}, fmt.Errorf("output %q header %q: %w", id, hf.Key, err)
			}
			hdrs = append(hdrs, compiledHeader{Name: hf.Key, Expr: cs})
		}
	}

	renderer, err := render.CompileRenderer(v)
	if err != nil {
		return CompiledOutput{}, fmt.Errorf("output %q: %w", id, err)
	}

	return CompiledOutput{
		ID:            id,
		Name:          name,
		Mode:          mode,
		TargetURL:     targetURL,
		SigningSecret: signingSecret,
		Headers:       hdrs,
		Renderer:      renderer,
	}, nil
}

func validateHeaderName(k string) error {
	if k == "" || len(k) > 128 {
		return fmt.Errorf("%w: invalid header name", ErrInvalidProgram)
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("%w: illegal character in header name", ErrInvalidProgram)
		}
	}
	// Block hop-by-hop, proxy, auth, reserved transport, and signature header overrides.
	low := strings.ToLower(k)
	if strings.HasPrefix(low, "x-maphook-") || (strings.HasPrefix(low, "x-") && strings.HasSuffix(low, "hook-signature")) {
		return fmt.Errorf("%w: restricted header %q", ErrInvalidProgram, k)
	}
	switch low {
	case "host", "content-length", "content-type", "user-agent", "transfer-encoding", "connection", "upgrade",
		"te", "trailer", "keep-alive", "proxy-connection", "proxy-authenticate",
		"proxy-authorization", "authorization", "cookie",
		"expect", "content-encoding", "accept-encoding",
		"x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-real-ip", "forwarded",
		"x-hook-signature", "x-hook-hop-count", "x-webhook-idempotency-key",
		"x-maphook-signature", "x-sievehook-signature", "x-spoolhook-signature":
		return fmt.Errorf("%w: restricted header %q", ErrInvalidProgram, k)
	}
	return nil
}

// Evaluate decodes in.Payload once with exact decimals and runs all compiled rules.
func (p *CompiledProgram) Evaluate(in EvalInput) (EvalResult, error) {
	doc, err := ir.DecodeJSON(in.Payload)
	if err != nil {
		return EvalResult{}, err
	}
	hdrKeys := make([]string, 0, len(in.Headers))
	for k, vals := range in.Headers {
		if len(vals) > 0 {
			hdrKeys = append(hdrKeys, k)
		}
	}
	sort.Slice(hdrKeys, func(i, j int) bool {
		li, lj := strings.ToLower(hdrKeys[i]), strings.ToLower(hdrKeys[j])
		if li != lj {
			return li < lj
		}
		return hdrKeys[i] < hdrKeys[j]
	})
	hdrFields := make([]ir.Field, 0, len(hdrKeys))
	for _, k := range hdrKeys {
		hdrFields = append(hdrFields, ir.Field{
			Key: strings.ToLower(k),
			Val: ir.String(strings.Join(in.Headers[k], ", ")),
		})
	}
	hdrObj := ir.Object(hdrFields)

	baseScope := jsonpath.Scope{
		Current: doc,
		Root:    doc,
		Headers: hdrObj,
		Vars:    make(map[string]ir.Value),
	}
	catalog := dict.Catalog{
		Inline: p.InlineMaps,
		Shared: in.SharedDicts,
	}

	res := EvalResult{
		Trace:      make([]RuleTrace, 0, len(p.Rules)),
		Dispatches: make([]Dispatch, 0, p.TotalOutputs),
	}

	maxNodes := p.Limits.MaxEvalNodes
	if maxNodes <= 0 {
		maxNodes = 250000
	}
	maxTotalBytes := p.Limits.MaxTotalOutputBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = 8 << 20
	}
	maxDispatchBytes := p.Limits.MaxDispatchBytes
	if maxDispatchBytes <= 0 {
		maxDispatchBytes = render.DefaultMaxDispatchBytes
	}
	budget := &expr.EvalBudget{
		Ctx:            in.Ctx,
		MaxNodes:       maxNodes,
		MaxOutputBytes: maxTotalBytes,
	}

	for _, rule := range p.Rules {
		rt := RuleTrace{
			RuleID:   rule.ID,
			RuleName: rule.Name,
			Enabled:  rule.Enabled,
		}
		if !rule.Enabled {
			res.Trace = append(res.Trace, rt)
			continue
		}
		if !rule.When.Eval(baseScope) {
			res.Trace = append(res.Trace, rt)
			continue
		}
		rt.Matched = true
		res.Matched = true

		var itemScopes []jsonpath.Scope
		if rule.Split == nil {
			itemScopes = []jsonpath.Scope{baseScope}
		} else {
			items, exceeded := rule.Split.EvalSequenceBounded(baseScope, p.Limits.MaxSplitItems)
			if exceeded || (p.Limits.MaxSplitItems > 0 && len(items) > p.Limits.MaxSplitItems) {
				return EvalResult{}, fmt.Errorf("%w: rule %q split produced %d items (limit %d)", ErrLimitExceeded, rule.ID, len(items), p.Limits.MaxSplitItems)
			}
			rt.SplitItems = len(items)
			res.SplitTotal += len(items)
			itemScopes = make([]jsonpath.Scope, 0, len(items))
			for idx, item := range items {
				vars := map[string]ir.Value{
					rule.SplitVar: item,
					"split_index": ir.MustInt64(int64(idx)),
					"split_count": ir.MustInt64(int64(len(items))),
				}
				itemScopes = append(itemScopes, jsonpath.Scope{
					Current: item, // Rebind '$' to split item while '$root' preserves outer envelope!
					Root:    doc,
					Headers: hdrObj,
					Vars:    vars,
				})
			}
		}

		for splitIdx, sc := range itemScopes {
			evalCtx := expr.EvalContext{
				Scope:  sc,
				Dicts:  catalog,
				Now:    in.Now,
				Budget: budget,
			}
			for _, out := range rule.Outputs {
				if p.Limits.MaxDispatchesPerEvent > 0 && len(res.Dispatches) >= p.Limits.MaxDispatchesPerEvent {
					return EvalResult{}, fmt.Errorf("%w: dispatches exceed limit (%d)", ErrLimitExceeded, p.Limits.MaxDispatchesPerEvent)
				}
				origMax := out.Renderer.MaxBytes
				if maxDispatchBytes > 0 && (origMax <= 0 || maxDispatchBytes < origMax) {
					rCopy := *out.Renderer
					rCopy.MaxBytes = maxDispatchBytes
					out.Renderer = &rCopy
				}
				body, ct, err := out.Renderer.Render(evalCtx)
				if err != nil {
					return EvalResult{}, err
				}
				var evalHdrs map[string]string
				if len(out.Headers) > 0 {
					if len(out.Headers) > MaxHeadersPerOutput {
						return EvalResult{}, fmt.Errorf("%w: output %q exceeds max %d headers", ErrLimitExceeded, out.ID, MaxHeadersPerOutput)
					}
					evalHdrs = make(map[string]string, len(out.Headers))
					totalHeaderBytes := 0
					for _, ch := range out.Headers {
						hv, err := ch.Expr.EvalString(evalCtx)
						if err != nil {
							if errors.Is(err, expr.ErrBudgetBytes) {
								return EvalResult{}, fmt.Errorf("%w: %w", ErrLimitExceeded, err)
							}
							return EvalResult{}, err
						}
						if len(hv) > MaxHeaderValueLen {
							return EvalResult{}, fmt.Errorf("%w: output %q header %q exceeds %d bytes", ErrLimitExceeded, out.ID, ch.Name, MaxHeaderValueLen)
						}
						hv = strings.Map(func(r rune) rune {
							if r < 0x20 || r == 0x7f {
								return -1
							}
							return r
						}, hv)
						if hv != "" {
							hdrBytes := len(ch.Name) + len(hv)
							totalHeaderBytes += hdrBytes
							if totalHeaderBytes > MaxTotalHeaderBytesPerDispatch {
								return EvalResult{}, fmt.Errorf("%w: output %q total headers exceed %d bytes", ErrLimitExceeded, out.ID, MaxTotalHeaderBytesPerDispatch)
							}
							if err := budget.AddBytes(hdrBytes); err != nil {
								return EvalResult{}, fmt.Errorf("%w: %v", ErrLimitExceeded, err)
							}
							evalHdrs[ch.Name] = hv
						}
					}
				}
				disp := Dispatch{
					RuleID:        rule.ID,
					RuleName:      rule.Name,
					OutputID:      out.ID,
					OutputName:    out.Name,
					Mode:          out.Mode,
					TargetURL:     out.TargetURL,
					SigningSecret: out.SigningSecret,
					Format:        out.Renderer.Format,
					ContentType:   ct,
					Headers:       evalHdrs,
					Body:          body,
					SplitIndex:    splitIdx,
				}
				if in.IncludeBody {
					disp.BodyPreview = string(body)
				}
				res.Dispatches = append(res.Dispatches, disp)
				rt.Dispatches++
				if out.Mode == ModeTee {
					res.TeeCount++
				} else {
					res.PrimaryCount++
				}
			}
		}

		res.Trace = append(res.Trace, rt)
		if rule.Stop {
			break
		}
	}

	return res, nil
}
