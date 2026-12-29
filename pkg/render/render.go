package render

import (
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dnoe/maplint/pkg/decimal"
	"github.com/dnoe/maplint/pkg/expr"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
	"github.com/dnoe/maplint/pkg/match"
)

const (
	FormatJSON       = "json"
	FormatNDJSON     = "ndjson"
	FormatCSV        = "csv"
	FormatTSV        = "tsv"
	FormatFixedWidth = "fixed_width"
	FormatXML        = "xml"
	FormatForm       = "form"

	MaxTemplateDepth        = 24
	MaxMapNesting           = 3
	MaxColumns              = 256
	MaxColumnWidth          = 4096
	MaxRenderedRows         = 10000
	DefaultMaxDispatchBytes = 1 << 20
)

var (
	ErrInvalidTemplate = errors.New("invalid output template")
	ErrRender          = errors.New("output render error")
	ErrColumnOverflow  = errors.New("fixed-width column value exceeds width")
	ErrOutputTooLarge  = errors.New("rendered output exceeds size limit")
)

// CompiledTemplate represents a pre-compiled output-shaped tree template.
type CompiledTemplate struct {
	kind      ir.Kind
	litBool   bool
	litNum    ir.Value
	strExpr   *expr.CompiledString
	arrItems  []*CompiledTemplate
	objFields []compiledField
	mapSpec   *compiledMapDirective
	ifSpec    *compiledIfDirective
	omitNulls bool
}

type compiledField struct {
	key  string
	tmpl *CompiledTemplate
}

type compiledMapDirective struct {
	source   jsonpath.CompiledPath
	asVar    string
	indexVar string
	filter   *match.CompiledExpr
	itemTmpl *CompiledTemplate
}

type compiledIfDirective struct {
	condMatch *match.CompiledExpr
	condExpr  *expr.CompiledString
	thenTmpl  *CompiledTemplate
	elseTmpl  *CompiledTemplate
}

// CompileTemplate compiles an ir.Value output-shaped template into a fast CompiledTemplate.
func CompileTemplate(v ir.Value, omitNulls bool) (*CompiledTemplate, error) {
	return compileTemplateNode(v, omitNulls, 0, 0)
}

func compileTemplateNode(v ir.Value, omitNulls bool, depth, mapDepth int) (*CompiledTemplate, error) {
	if depth > MaxTemplateDepth {
		return nil, fmt.Errorf("%w: template depth exceeds %d", ErrInvalidTemplate, MaxTemplateDepth)
	}
	switch v.Kind {
	case ir.KindNull:
		return &CompiledTemplate{kind: ir.KindNull}, nil
	case ir.KindBool:
		return &CompiledTemplate{kind: ir.KindBool, litBool: v.Bool}, nil
	case ir.KindNumber:
		return &CompiledTemplate{kind: ir.KindNumber, litNum: v}, nil
	case ir.KindString:
		cs, err := expr.CompileString(v.Str)
		if err != nil {
			return nil, err
		}
		return &CompiledTemplate{kind: ir.KindString, strExpr: &cs}, nil
	case ir.KindArray:
		items := make([]*CompiledTemplate, len(v.Arr))
		for i, el := range v.Arr {
			ct, err := compileTemplateNode(el, omitNulls, depth+1, mapDepth)
			if err != nil {
				return nil, err
			}
			items[i] = ct
		}
		return &CompiledTemplate{kind: ir.KindArray, arrItems: items}, nil
	case ir.KindObject:
		if mapVal, hasMap := v.Get("$map"); hasMap {
			return compileMapDirective(v, mapVal, omitNulls, depth, mapDepth)
		}
		if ifVal, hasIf := v.Get("$if"); hasIf {
			return compileIfDirective(v, ifVal, omitNulls, depth, mapDepth)
		}
		localOmit := omitNulls
		if omVal, hasOmit := v.Get("$omit_nulls"); hasOmit {
			if omVal.Kind != ir.KindBool {
				return nil, fmt.Errorf("%w: '$omit_nulls' must be a boolean", ErrInvalidTemplate)
			}
			localOmit = omVal.Bool
		}
		fields := make([]compiledField, 0, len(v.Fields))
		for _, f := range v.Fields {
			if f.Key == "$omit_nulls" {
				continue
			}
			ct, err := compileTemplateNode(f.Val, localOmit, depth+1, mapDepth)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", f.Key, err)
			}
			fields = append(fields, compiledField{key: f.Key, tmpl: ct})
		}
		return &CompiledTemplate{kind: ir.KindObject, objFields: fields, omitNulls: localOmit}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported template node kind %v", ErrInvalidTemplate, v.Kind)
	}
}

func compileMapDirective(v ir.Value, mapVal ir.Value, omitNulls bool, depth, mapDepth int) (*CompiledTemplate, error) {
	if mapDepth+1 > MaxMapNesting {
		return nil, fmt.Errorf("%w: '$map' nesting depth exceeds max %d", ErrInvalidTemplate, MaxMapNesting)
	}
	for _, f := range v.Fields {
		switch f.Key {
		case "$map", "$as", "$filter", "$template":
		default:
			return nil, fmt.Errorf("%w: unknown '$map' directive key %q", ErrInvalidTemplate, f.Key)
		}
	}
	if mapVal.Kind != ir.KindString {
		return nil, fmt.Errorf("%w: '$map' must be a JSONPath string", ErrInvalidTemplate)
	}
	srcPath, err := jsonpath.Compile(mapVal.Str)
	if err != nil {
		return nil, fmt.Errorf("%w: '$map': %v", ErrInvalidTemplate, err)
	}
	asVar := "item"
	if asVal, ok := v.Get("$as"); ok {
		if asVal.Kind != ir.KindString {
			return nil, fmt.Errorf("%w: '$as' must be a non-empty variable name", ErrInvalidTemplate)
		}
		asVar = strings.TrimSpace(asVal.Str)
		if err := jsonpath.ValidateVarName(asVar); err != nil {
			return nil, fmt.Errorf("%w: '$as': %v", ErrInvalidTemplate, err)
		}
	}
	var filterExpr *match.CompiledExpr
	if fVal, ok := v.Get("$filter"); ok {
		filterExpr, err = match.Compile(fVal)
		if err != nil {
			return nil, fmt.Errorf("%w: '$filter': %v", ErrInvalidTemplate, err)
		}
	}
	tmplVal, ok := v.Get("$template")
	if !ok {
		return nil, fmt.Errorf("%w: '$map' requires '$template'", ErrInvalidTemplate)
	}
	itemCT, err := compileTemplateNode(tmplVal, omitNulls, depth+1, mapDepth+1)
	if err != nil {
		return nil, err
	}
	return &CompiledTemplate{
		mapSpec: &compiledMapDirective{
			source:   srcPath,
			asVar:    asVar,
			indexVar: asVar + "_index",
			filter:   filterExpr,
			itemTmpl: itemCT,
		},
	}, nil
}

func compileIfDirective(v ir.Value, ifVal ir.Value, omitNulls bool, depth, mapDepth int) (*CompiledTemplate, error) {
	for _, f := range v.Fields {
		switch f.Key {
		case "$if", "$then", "$else":
		default:
			return nil, fmt.Errorf("%w: unknown '$if' directive key %q", ErrInvalidTemplate, f.Key)
		}
	}
	spec := &compiledIfDirective{}
	switch ifVal.Kind {
	case ir.KindObject:
		m, err := match.Compile(ifVal)
		if err != nil {
			return nil, fmt.Errorf("%w: '$if': %v", ErrInvalidTemplate, err)
		}
		spec.condMatch = m
	case ir.KindString:
		cs, err := expr.CompileString(ifVal.Str)
		if err != nil {
			return nil, fmt.Errorf("%w: '$if': %v", ErrInvalidTemplate, err)
		}
		spec.condExpr = &cs
	default:
		return nil, fmt.Errorf("%w: '$if' must be a match object or '${...}' expression string", ErrInvalidTemplate)
	}
	thenVal, ok := v.Get("$then")
	if !ok {
		return nil, fmt.Errorf("%w: '$if' requires '$then'", ErrInvalidTemplate)
	}
	var err error
	spec.thenTmpl, err = compileTemplateNode(thenVal, omitNulls, depth+1, mapDepth)
	if err != nil {
		return nil, err
	}
	if elseVal, hasElse := v.Get("$else"); hasElse {
		spec.elseTmpl, err = compileTemplateNode(elseVal, omitNulls, depth+1, mapDepth)
		if err != nil {
			return nil, err
		}
	}
	return &CompiledTemplate{ifSpec: spec}, nil
}

// Eval evaluates the compiled output-shaped template into an ordered ir.Value.
func (ct *CompiledTemplate) Eval(ctx expr.EvalContext) (ir.Value, bool, error) {
	if err := ctx.Budget.Step(); err != nil {
		return ir.Value{}, false, err
	}
	if ct.mapSpec != nil {
		items, exceeded := ct.mapSpec.source.EvalSequenceBounded(ctx.Scope, MaxRenderedRows)
		if exceeded || len(items) > MaxRenderedRows {
			return ir.Value{}, false, fmt.Errorf("%w: $map produced %d rows (max %d)", ErrRender, len(items), MaxRenderedRows)
		}
		if err := ctx.Budget.AddAllocBytes(2); err != nil {
			return ir.Value{}, false, err
		}
		out := make([]ir.Value, 0, len(items))
		for idx, elem := range items {
			if err := ctx.Budget.Step(); err != nil {
				return ir.Value{}, false, err
			}
			childCtx := withBoundVar(ctx, ct.mapSpec.asVar, elem, ct.mapSpec.indexVar, ir.MustInt64(int64(idx)))
			if ct.mapSpec.filter != nil && !ct.mapSpec.filter.Eval(childCtx.Scope) {
				continue
			}
			mapped, include, err := ct.mapSpec.itemTmpl.Eval(childCtx)
			if err != nil {
				return ir.Value{}, false, err
			}
			if include {
				if err := ctx.Budget.AddAllocBytes(1); err != nil {
					return ir.Value{}, false, err
				}
				out = append(out, mapped)
			}
		}
		return ir.Array(out), true, nil
	}
	if ct.ifSpec != nil {
		matched := false
		if ct.ifSpec.condMatch != nil {
			matched = ct.ifSpec.condMatch.Eval(ctx.Scope)
		} else if ct.ifSpec.condExpr != nil {
			v, err := ct.ifSpec.condExpr.Eval(ctx)
			if err != nil {
				return ir.Value{}, false, err
			}
			matched = expr.IsTruthy(v)
		}
		if matched {
			return ct.ifSpec.thenTmpl.Eval(ctx)
		}
		if ct.ifSpec.elseTmpl != nil {
			return ct.ifSpec.elseTmpl.Eval(ctx)
		}
		return ir.Null(), false, nil
	}
	switch ct.kind {
	case ir.KindNull:
		if err := ctx.Budget.AddAllocBytes(4); err != nil {
			return ir.Value{}, false, err
		}
		return ir.Null(), true, nil
	case ir.KindBool:
		n := 5
		if ct.litBool {
			n = 4
		}
		if err := ctx.Budget.AddAllocBytes(n); err != nil {
			return ir.Value{}, false, err
		}
		return ir.Bool(ct.litBool), true, nil
	case ir.KindNumber:
		if err := ctx.Budget.AddAllocBytes(len(ct.litNum.Num)); err != nil {
			return ir.Value{}, false, err
		}
		return ct.litNum, true, nil
	case ir.KindString:
		before := ctx.Budget.AllocBytesSnapshot()
		v, err := ct.strExpr.Eval(ctx)
		if err != nil {
			return ir.Value{}, false, err
		}
		already := ctx.Budget.AllocBytesSnapshot() - before
		est := estimateIRBytes(v, ctx.Budget.RemainingAllocBytes()+already+1)
		if est > already {
			if err := ctx.Budget.AddAllocBytes(est - already); err != nil {
				return ir.Value{}, false, err
			}
		}
		return v, true, nil
	case ir.KindArray:
		if err := ctx.Budget.AddAllocBytes(2); err != nil {
			return ir.Value{}, false, err
		}
		arr := make([]ir.Value, 0, len(ct.arrItems))
		for _, child := range ct.arrItems {
			v, include, err := child.Eval(ctx)
			if err != nil {
				return ir.Value{}, false, err
			}
			if include {
				if err := ctx.Budget.AddAllocBytes(1); err != nil {
					return ir.Value{}, false, err
				}
				arr = append(arr, v)
			}
		}
		return ir.Array(arr), true, nil
	case ir.KindObject:
		if err := ctx.Budget.AddAllocBytes(2); err != nil {
			return ir.Value{}, false, err
		}
		fields := make([]ir.Field, 0, len(ct.objFields))
		for _, f := range ct.objFields {
			v, include, err := f.tmpl.Eval(ctx)
			if err != nil {
				return ir.Value{}, false, err
			}
			if !include {
				continue
			}
			if ct.omitNulls && v.Kind == ir.KindNull {
				continue
			}
			if err := ctx.Budget.AddAllocBytes(len(f.key) + 4); err != nil {
				return ir.Value{}, false, err
			}
			fields = append(fields, ir.Field{Key: f.key, Val: v})
		}
		return ir.Object(fields), true, nil
	default:
		return ir.Null(), true, nil
	}
}

func estimateIRBytes(v ir.Value, limit int) int {
	switch v.Kind {
	case ir.KindNull:
		return 4
	case ir.KindBool:
		if v.Bool {
			return 4
		}
		return 5
	case ir.KindNumber:
		return len(v.Num)
	case ir.KindString:
		return len(v.Str) + 2
	case ir.KindArray:
		total := 2
		for _, el := range v.Arr {
			total += 1 + estimateIRBytes(el, limit-total)
			if total > limit {
				return total
			}
		}
		return total
	case ir.KindObject:
		total := 2
		for _, f := range v.Fields {
			total += len(f.Key) + 4 + estimateIRBytes(f.Val, limit-total)
			if total > limit {
				return total
			}
		}
		return total
	default:
		return 4
	}
}

func withBoundVar(ctx expr.EvalContext, k1 string, v1 ir.Value, k2 string, v2 ir.Value) expr.EvalContext {
	nextVars := make(map[string]ir.Value, len(ctx.Scope.Vars)+2)
	for k, v := range ctx.Scope.Vars {
		nextVars[k] = v
	}
	nextVars[k1] = v1
	if k2 != "" {
		nextVars[k2] = v2
	}
	next := ctx
	next.Scope.Vars = nextVars
	return next
}

// ColumnSpec defines one column for CSV/TSV/delimited or Fixed-Width output.
type CompiledColumn struct {
	Name     string
	Expr     expr.CompiledString
	Width    int
	Align    string // "left" | "right"
	Pad      rune
	Truncate bool
}

// CompiledRenderer holds format-specific pre-compiled templates, columns, and serializer options.
type CompiledRenderer struct {
	Format      string
	ContentType string

	// Tree-based formats (json, ndjson, xml, form)
	Template  *CompiledTemplate
	Pretty    bool
	OmitNulls bool

	// Row iteration option (csv, tsv, fixed_width, ndjson)
	RowsFrom  *jsonpath.CompiledPath
	RowVar    string
	RowFilter *match.CompiledExpr

	// Tabular / Fixed-width
	Columns        []CompiledColumn
	HeaderColumns  []CompiledColumn
	TrailerColumns []CompiledColumn
	Delimiter      rune
	IncludeHeader  bool
	EscapeFormulas bool
	LineEnding     string

	// XML options
	XMLRoot        string
	XMLItemTag     string
	XMLDeclaration bool

	MaxBytes int
}

func NormalizeFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", FormatJSON:
		return FormatJSON, nil
	case FormatNDJSON, "jsonl":
		return FormatNDJSON, nil
	case FormatCSV, "delimited":
		return FormatCSV, nil
	case FormatTSV:
		return FormatTSV, nil
	case FormatFixedWidth, "fixed", "flat_file":
		return FormatFixedWidth, nil
	case FormatXML:
		return FormatXML, nil
	case FormatForm, "urlencoded", "x-www-form-urlencoded":
		return FormatForm, nil
	default:
		return "", fmt.Errorf("%w: unsupported output format %q", ErrInvalidTemplate, raw)
	}
}

// CompileRenderer compiles format options + `template` or `columns` from an OutputSpec IR object.
func CompileRenderer(specObj ir.Value) (*CompiledRenderer, error) {
	fmtRaw := "json"
	if fv, ok := specObj.Get("format"); ok && fv.Kind == ir.KindString {
		fmtRaw = fv.Str
	}
	format, err := NormalizeFormat(fmtRaw)
	if err != nil {
		return nil, err
	}

	r := &CompiledRenderer{
		Format:         format,
		IncludeHeader:  true,
		EscapeFormulas: true,
		LineEnding:     "\n",
		Delimiter:      ',',
		RowVar:         "item",
		XMLRoot:        "envelope",
		XMLItemTag:     "item",
		XMLDeclaration: true,
		MaxBytes:       DefaultMaxDispatchBytes,
	}

	if pv, ok := specObj.Get("pretty"); ok {
		if pv.Kind != ir.KindBool {
			return nil, fmt.Errorf("%w: 'pretty' must be a boolean", ErrInvalidTemplate)
		}
		r.Pretty = pv.Bool
	}
	if ov, ok := specObj.Get("omit_nulls"); ok {
		if ov.Kind != ir.KindBool {
			return nil, fmt.Errorf("%w: 'omit_nulls' must be a boolean", ErrInvalidTemplate)
		}
		r.OmitNulls = ov.Bool
	}
	if le, ok := specObj.Get("line_ending"); ok && le.Kind == ir.KindString {
		switch strings.ToLower(le.Str) {
		case "\r\n", "crlf":
			r.LineEnding = "\r\n"
		case "\n", "lf", "":
			r.LineEnding = "\n"
		default:
			return nil, fmt.Errorf("%w: line_ending must be 'lf' or 'crlf'", ErrInvalidTemplate)
		}
	}
	if rv, ok := specObj.Get("rows_from"); ok && rv.Kind == ir.KindString && strings.TrimSpace(rv.Str) != "" {
		cp, err := jsonpath.Compile(rv.Str)
		if err != nil {
			return nil, fmt.Errorf("%w: rows_from: %v", ErrInvalidTemplate, err)
		}
		r.RowsFrom = &cp
	}
	if rvar, ok := specObj.Get("row_var"); ok && rvar.Kind != ir.KindNull {
		if rvar.Kind != ir.KindString {
			return nil, fmt.Errorf("%w: 'row_var' must be a string", ErrInvalidTemplate)
		}
		rv := strings.TrimSpace(rvar.Str)
		if err := jsonpath.ValidateVarName(rv); err != nil {
			return nil, fmt.Errorf("%w: row_var: %v", ErrInvalidTemplate, err)
		}
		r.RowVar = rv
	}
	if rf, ok := specObj.Get("row_filter"); ok {
		mf, err := match.Compile(rf)
		if err != nil {
			return nil, fmt.Errorf("%w: row_filter: %v", ErrInvalidTemplate, err)
		}
		r.RowFilter = mf
	}

	switch format {
	case FormatJSON, FormatNDJSON:
		if format == FormatJSON {
			r.ContentType = "application/json; charset=utf-8"
		} else {
			r.ContentType = "application/x-ndjson; charset=utf-8"
		}
		tmplVal, ok := specObj.Get("template")
		if !ok {
			return nil, fmt.Errorf("%w: format %q requires 'template'", ErrInvalidTemplate, format)
		}
		ct, err := CompileTemplate(tmplVal, r.OmitNulls)
		if err != nil {
			return nil, err
		}
		r.Template = ct

	case FormatCSV, FormatTSV:
		if format == FormatTSV {
			r.Delimiter = '\t'
			r.ContentType = "text/tab-separated-values; charset=utf-8"
		} else {
			r.ContentType = "text/csv; charset=utf-8"
		}
		if dv, ok := specObj.Get("delimiter"); ok && dv.Kind == ir.KindString && dv.Str != "" {
			switch strings.ToLower(dv.Str) {
			case "tab", "\\t", "\t":
				r.Delimiter = '\t'
				r.ContentType = "text/tab-separated-values; charset=utf-8"
			default:
				if utf8.RuneCountInString(dv.Str) != 1 {
					return nil, fmt.Errorf("%w: delimiter must be a single character", ErrInvalidTemplate)
				}
				delim, _ := utf8.DecodeRuneInString(dv.Str)
				if delim == 0 || delim == '"' || delim == '\r' || delim == '\n' || delim == utf8.RuneError || !utf8.ValidRune(delim) {
					return nil, fmt.Errorf("%w: invalid CSV delimiter %q", ErrInvalidTemplate, dv.Str)
				}
				r.Delimiter = delim
			}
		}
		if ih, ok := specObj.Get("include_header"); ok {
			if ih.Kind != ir.KindBool {
				return nil, fmt.Errorf("%w: 'include_header' must be a boolean", ErrInvalidTemplate)
			}
			r.IncludeHeader = ih.Bool
		}
		if ef, ok := specObj.Get("escape_formulas"); ok {
			if ef.Kind != ir.KindBool {
				return nil, fmt.Errorf("%w: 'escape_formulas' must be a boolean", ErrInvalidTemplate)
			}
			r.EscapeFormulas = ef.Bool
		}
		colsVal, ok := specObj.Get("columns")
		if !ok {
			return nil, fmt.Errorf("%w: format %q requires 'columns'", ErrInvalidTemplate, format)
		}
		cols, err := compileColumns(colsVal, false)
		if err != nil {
			return nil, err
		}
		r.Columns = cols

	case FormatFixedWidth:
		r.ContentType = "text/plain; charset=utf-8"
		colsVal, ok := specObj.Get("columns")
		if !ok {
			return nil, fmt.Errorf("%w: format 'fixed_width' requires 'columns'", ErrInvalidTemplate)
		}
		cols, err := compileColumns(colsVal, true)
		if err != nil {
			return nil, err
		}
		r.Columns = cols
		if hVal, ok := specObj.Get("header_columns"); ok && hVal.Kind != ir.KindNull {
			hCols, err := compileColumns(hVal, true)
			if err != nil {
				return nil, fmt.Errorf("header_columns: %w", err)
			}
			r.HeaderColumns = hCols
		}
		if tVal, ok := specObj.Get("trailer_columns"); ok && tVal.Kind != ir.KindNull {
			tCols, err := compileColumns(tVal, true)
			if err != nil {
				return nil, fmt.Errorf("trailer_columns: %w", err)
			}
			r.TrailerColumns = tCols
		}

	case FormatXML:
		r.ContentType = "application/xml; charset=utf-8"
		if xr, ok := specObj.Get("xml_root"); ok && xr.Kind == ir.KindString && strings.TrimSpace(xr.Str) != "" {
			if err := validateXMLName(xr.Str); err != nil {
				return nil, err
			}
			r.XMLRoot = strings.TrimSpace(xr.Str)
		}
		if xi, ok := specObj.Get("xml_item_tag"); ok && xi.Kind == ir.KindString && strings.TrimSpace(xi.Str) != "" {
			if err := validateXMLName(xi.Str); err != nil {
				return nil, err
			}
			r.XMLItemTag = strings.TrimSpace(xi.Str)
		}
		if xd, ok := specObj.Get("xml_declaration"); ok {
			if xd.Kind != ir.KindBool {
				return nil, fmt.Errorf("%w: 'xml_declaration' must be a boolean", ErrInvalidTemplate)
			}
			r.XMLDeclaration = xd.Bool
		}
		tmplVal, ok := specObj.Get("template")
		if !ok {
			return nil, fmt.Errorf("%w: format 'xml' requires 'template'", ErrInvalidTemplate)
		}
		ct, err := CompileTemplate(tmplVal, r.OmitNulls)
		if err != nil {
			return nil, err
		}
		if err := validateXMLTemplate(ct); err != nil {
			return nil, err
		}
		r.Template = ct

	case FormatForm:
		r.ContentType = "application/x-www-form-urlencoded"
		tmplVal, ok := specObj.Get("template")
		if !ok || tmplVal.Kind != ir.KindObject {
			return nil, fmt.Errorf("%w: format 'form' requires object 'template'", ErrInvalidTemplate)
		}
		ct, err := CompileTemplate(tmplVal, r.OmitNulls)
		if err != nil {
			return nil, err
		}
		r.Template = ct
	}

	if ctOverride, ok := specObj.Get("content_type"); ok && ctOverride.Kind == ir.KindString && strings.TrimSpace(ctOverride.Str) != "" {
		rawCT := ctOverride.Str
		if strings.ContainsAny(rawCT, "\r\n\x00") || rawCT != sanitizeControlChars(rawCT) {
			return nil, fmt.Errorf("%w: invalid characters in content_type", ErrInvalidTemplate)
		}
		trimmedCT := strings.TrimSpace(rawCT)
		if mt, _, err := mime.ParseMediaType(trimmedCT); err != nil || !strings.Contains(mt, "/") {
			return nil, fmt.Errorf("%w: invalid content_type %q", ErrInvalidTemplate, trimmedCT)
		}
		r.ContentType = trimmedCT
	}
	return r, nil
}

func compileColumns(v ir.Value, requireWidth bool) ([]CompiledColumn, error) {
	if v.Kind != ir.KindArray || len(v.Arr) == 0 || len(v.Arr) > MaxColumns {
		return nil, fmt.Errorf("%w: columns must be a non-empty array (max %d)", ErrInvalidTemplate, MaxColumns)
	}
	out := make([]CompiledColumn, 0, len(v.Arr))
	for i, item := range v.Arr {
		if item.Kind != ir.KindObject {
			return nil, fmt.Errorf("%w: column[%d] must be an object", ErrInvalidTemplate, i)
		}
		for _, f := range item.Fields {
			switch f.Key {
			case "name", "header", "expr", "value", "width", "align", "pad", "truncate":
			default:
				return nil, fmt.Errorf("%w: column[%d] unknown key %q", ErrInvalidTemplate, i, f.Key)
			}
		}
		nameVal, hasName := item.Get("name")
		if !hasName || (nameVal.Kind == ir.KindString && nameVal.Str == "") {
			if hv, hasH := item.Get("header"); hasH {
				nameVal = hv
				hasName = true
			}
		}
		if hasName && nameVal.Kind != ir.KindNull && nameVal.Kind != ir.KindString {
			return nil, fmt.Errorf("%w: column[%d] 'name' must be a string", ErrInvalidTemplate, i)
		}
		name := nameVal.Str
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		exprVal, hasExpr := item.Get("expr")
		if !hasExpr {
			exprVal, hasExpr = item.Get("value")
		}
		if !hasExpr {
			return nil, fmt.Errorf("%w: column %q requires 'expr'", ErrInvalidTemplate, name)
		}
		exprStr, err := exprVal.ScalarString()
		if err != nil {
			return nil, err
		}
		cs, err := expr.CompileString(exprStr)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", name, err)
		}
		col := CompiledColumn{
			Name:  name,
			Expr:  cs,
			Align: "left",
			Pad:   ' ',
		}
		if requireWidth {
			wVal, hasW := item.Get("width")
			if !hasW || wVal.Kind != ir.KindNumber {
				return nil, fmt.Errorf("%w: fixed_width column %q requires numeric 'width'", ErrInvalidTemplate, name)
			}
			w, err := strconv.Atoi(wVal.Num.String())
			if err != nil || w <= 0 || w > MaxColumnWidth {
				return nil, fmt.Errorf("%w: fixed_width column %q width must be 1..%d", ErrInvalidTemplate, name, MaxColumnWidth)
			}
			col.Width = w
			if av, ok := item.Get("align"); ok && av.Kind == ir.KindString {
				switch strings.ToLower(strings.TrimSpace(av.Str)) {
				case "", "left":
					col.Align = "left"
				case "right":
					col.Align = "right"
				default:
					return nil, fmt.Errorf("%w: column %q align must be 'left' or 'right'", ErrInvalidTemplate, name)
				}
			}
			if pv, ok := item.Get("pad"); ok && pv.Kind == ir.KindString && pv.Str != "" {
				if utf8.RuneCountInString(pv.Str) != 1 {
					return nil, fmt.Errorf("%w: column %q pad must be a single character", ErrInvalidTemplate, name)
				}
				col.Pad, _ = utf8.DecodeRuneInString(pv.Str)
			}
			if tv, ok := item.Get("truncate"); ok {
				if tv.Kind != ir.KindBool {
					return nil, fmt.Errorf("%w: column %q 'truncate' must be a boolean", ErrInvalidTemplate, name)
				}
				col.Truncate = tv.Bool
			}
		}
		out = append(out, col)
	}
	return out, nil
}

type limitedBuffer struct {
	buf    bytes.Buffer
	max    int
	budget *expr.EvalBudget
	err    error
}

func newLimitedBuffer(ctx expr.EvalContext, maxBytes int) *limitedBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDispatchBytes
	}
	if ctx.Budget != nil {
		if rem := ctx.Budget.RemainingBytes(maxBytes); rem < maxBytes {
			maxBytes = rem
		}
	}
	return &limitedBuffer{max: maxBytes, budget: ctx.Budget}
}

func (lb *limitedBuffer) checkAdd(n int) error {
	if lb.err != nil {
		return lb.err
	}
	if n <= 0 {
		return nil
	}
	if lb.max >= 0 && lb.buf.Len()+n > lb.max {
		lb.err = fmt.Errorf("%w: rendered payload exceeds byte cap", ErrOutputTooLarge)
		return lb.err
	}
	if err := lb.budget.AddBytes(n); err != nil {
		lb.err = err
		return err
	}
	return nil
}

func (lb *limitedBuffer) Write(p []byte) (int, error) {
	if err := lb.checkAdd(len(p)); err != nil {
		return 0, err
	}
	return lb.buf.Write(p)
}

func (lb *limitedBuffer) WriteByte(c byte) error {
	if err := lb.checkAdd(1); err != nil {
		return err
	}
	return lb.buf.WriteByte(c)
}

func (lb *limitedBuffer) WriteString(s string) (int, error) {
	if err := lb.checkAdd(len(s)); err != nil {
		return 0, err
	}
	return lb.buf.WriteString(s)
}

func (lb *limitedBuffer) remaining() int {
	if lb.max < 0 {
		return DefaultMaxDispatchBytes
	}
	rem := lb.max - lb.buf.Len()
	if rem < 0 {
		return 0
	}
	return rem
}

func (lb *limitedBuffer) Bytes() []byte {
	return lb.buf.Bytes()
}

func sanitizeControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// escapeCSVFormula neutralizes spreadsheet formula injection while preserving signed numbers (e.g., -19.99).
func escapeCSVFormula(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '@', '\t', '\r':
		return "'" + s
	case '-':
		if err := decimal.ValidateSyntax(s); err == nil {
			return s
		}
		return "'" + s
	default:
		return s
	}
}

// Render evaluates and serializes an output payload according to the compiled format rules.
func (r *CompiledRenderer) Render(ctx expr.EvalContext) ([]byte, string, error) {
	maxBytes := r.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDispatchBytes
	}
	if ctx.Budget != nil {
		rem := ctx.Budget.RemainingBytes(maxBytes)
		if rem < maxBytes {
			maxBytes = rem
		}
		ctx.Budget.BeginDispatch(maxBytes)
		defer ctx.Budget.EndDispatch()
	}
	switch r.Format {
	case FormatJSON:
		val, _, err := r.Template.Eval(ctx)
		if err != nil {
			return nil, "", err
		}
		b, err := ir.EncodeJSONBounded(val, r.Pretty, maxBytes)
		if err != nil {
			return nil, "", err
		}
		if err := ctx.Budget.AddBytes(len(b)); err != nil {
			return nil, "", err
		}
		return b, r.ContentType, nil

	case FormatNDJSON:
		return r.renderNDJSON(ctx)

	case FormatCSV, FormatTSV:
		return r.renderCSV(ctx)

	case FormatFixedWidth:
		return r.renderFixedWidth(ctx)

	case FormatXML:
		val, _, err := r.Template.Eval(ctx)
		if err != nil {
			return nil, "", err
		}
		b, err := r.encodeXML(ctx, val)
		return b, r.ContentType, err

	case FormatForm:
		val, _, err := r.Template.Eval(ctx)
		if err != nil {
			return nil, "", err
		}
		b, err := encodeForm(ctx, val, maxBytes)
		return b, r.ContentType, err

	default:
		return nil, "", fmt.Errorf("%w: unknown format %q", ErrRender, r.Format)
	}
}

func (r *CompiledRenderer) resolveRowContexts(ctx expr.EvalContext) ([]expr.EvalContext, error) {
	if r.RowsFrom == nil {
		if r.RowFilter != nil && !r.RowFilter.Eval(ctx.Scope) {
			return nil, nil
		}
		return []expr.EvalContext{ctx}, nil
	}
	items, exceeded := r.RowsFrom.EvalSequenceBounded(ctx.Scope, MaxRenderedRows)
	if exceeded || len(items) > MaxRenderedRows {
		return nil, fmt.Errorf("%w: rows_from produced %d rows (max %d)", ErrRender, len(items), MaxRenderedRows)
	}
	out := make([]expr.EvalContext, 0, len(items))
	idxVar := r.RowVar + "_index"
	for idx, it := range items {
		child := withBoundVar(ctx, r.RowVar, it, idxVar, ir.MustInt64(int64(idx)))
		if r.RowFilter != nil && !r.RowFilter.Eval(child.Scope) {
			continue
		}
		out = append(out, child)
	}
	return out, nil
}

func (r *CompiledRenderer) renderNDJSON(ctx expr.EvalContext) ([]byte, string, error) {
	lb := newLimitedBuffer(ctx, r.MaxBytes)
	if r.RowsFrom != nil {
		rows, err := r.resolveRowContexts(ctx)
		if err != nil {
			return nil, "", err
		}
		for _, rowCtx := range rows {
			if err := ctx.Budget.Step(); err != nil {
				return nil, "", err
			}
			v, include, err := r.Template.Eval(rowCtx)
			if err != nil {
				return nil, "", err
			}
			if !include {
				continue
			}
			rem := lb.remaining()
			if rem <= 0 {
				return nil, "", fmt.Errorf("%w: rendered payload exceeds byte cap", ErrOutputTooLarge)
			}
			line, err := ir.EncodeJSONBounded(v, false, rem)
			if err != nil {
				return nil, "", err
			}
			if _, err := lb.Write(line); err != nil {
				return nil, "", err
			}
			if _, err := lb.WriteString(r.LineEnding); err != nil {
				return nil, "", err
			}
		}
		return lb.Bytes(), r.ContentType, nil
	}

	val, _, err := r.Template.Eval(ctx)
	if err != nil {
		return nil, "", err
	}
	if val.Kind == ir.KindArray {
		for _, el := range val.Arr {
			if err := ctx.Budget.Step(); err != nil {
				return nil, "", err
			}
			rem := lb.remaining()
			if rem <= 0 {
				return nil, "", fmt.Errorf("%w: rendered payload exceeds byte cap", ErrOutputTooLarge)
			}
			line, err := ir.EncodeJSONBounded(el, false, rem)
			if err != nil {
				return nil, "", err
			}
			if _, err := lb.Write(line); err != nil {
				return nil, "", err
			}
			if _, err := lb.WriteString(r.LineEnding); err != nil {
				return nil, "", err
			}
		}
		return lb.Bytes(), r.ContentType, nil
	}
	rem := lb.remaining()
	if rem <= 0 {
		return nil, "", fmt.Errorf("%w: rendered payload exceeds byte cap", ErrOutputTooLarge)
	}
	line, err := ir.EncodeJSONBounded(val, false, rem)
	if err != nil {
		return nil, "", err
	}
	if _, err := lb.Write(line); err != nil {
		return nil, "", err
	}
	if _, err := lb.WriteString(r.LineEnding); err != nil {
		return nil, "", err
	}
	return lb.Bytes(), r.ContentType, nil
}

func (r *CompiledRenderer) renderCSV(ctx expr.EvalContext) ([]byte, string, error) {
	rows, err := r.resolveRowContexts(ctx)
	if err != nil {
		return nil, "", err
	}
	lb := newLimitedBuffer(ctx, r.MaxBytes)
	w := csv.NewWriter(lb)
	w.Comma = r.Delimiter
	w.UseCRLF = r.LineEnding == "\r\n"

	if r.IncludeHeader {
		hdr := make([]string, len(r.Columns))
		for i, c := range r.Columns {
			hdr[i] = c.Name
			if r.EscapeFormulas {
				hdr[i] = escapeCSVFormula(hdr[i])
			}
		}
		if err := w.Write(hdr); err != nil {
			return nil, "", err
		}
	}

	rec := make([]string, len(r.Columns))
	for _, rowCtx := range rows {
		if err := ctx.Budget.Step(); err != nil {
			return nil, "", err
		}
		for i, c := range r.Columns {
			s, err := c.Expr.EvalString(rowCtx)
			if err != nil {
				return nil, "", err
			}
			if r.EscapeFormulas {
				s = escapeCSVFormula(s)
			}
			rec[i] = s
		}
		if err := w.Write(rec); err != nil {
			return nil, "", err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, "", err
	}
	return lb.Bytes(), r.ContentType, nil
}

func (r *CompiledRenderer) renderFixedWidth(ctx expr.EvalContext) ([]byte, string, error) {
	rows, err := r.resolveRowContexts(ctx)
	if err != nil {
		return nil, "", err
	}
	lb := newLimitedBuffer(ctx, r.MaxBytes)
	rowCountCtx := withBoundVar(ctx, "row_count", ir.MustInt64(int64(len(rows))), "", ir.Null())

	if len(r.HeaderColumns) > 0 {
		if err := writeFixedLine(lb, r.HeaderColumns, rowCountCtx, r.LineEnding); err != nil {
			return nil, "", err
		}
	}
	for _, rowCtx := range rows {
		if err := ctx.Budget.Step(); err != nil {
			return nil, "", err
		}
		if err := writeFixedLine(lb, r.Columns, rowCtx, r.LineEnding); err != nil {
			return nil, "", err
		}
	}
	if len(r.TrailerColumns) > 0 {
		if err := writeFixedLine(lb, r.TrailerColumns, rowCountCtx, r.LineEnding); err != nil {
			return nil, "", err
		}
	}
	return lb.Bytes(), r.ContentType, nil
}

func writeFixedLine(lb *limitedBuffer, cols []CompiledColumn, ctx expr.EvalContext, lineEnding string) error {
	for _, c := range cols {
		raw, err := c.Expr.EvalString(ctx)
		if err != nil {
			return err
		}
		// Strip accidental embedded CR/LF in fixed-width cells.
		raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " ")
		runes := []rune(raw)
		if len(runes) > c.Width {
			if !c.Truncate {
				return fmt.Errorf("%w: column %q length %d exceeds width %d", ErrColumnOverflow, c.Name, len(runes), c.Width)
			}
			if c.Align == "right" {
				runes = runes[len(runes)-c.Width:]
			} else {
				runes = runes[:c.Width]
			}
		}
		padCount := c.Width - len(runes)
		if padCount == 0 {
			if _, err := lb.WriteString(string(runes)); err != nil {
				return err
			}
			continue
		}
		padStr := strings.Repeat(string(c.Pad), padCount)
		if c.Align == "right" {
			if _, err := lb.WriteString(padStr); err != nil {
				return err
			}
			if _, err := lb.WriteString(string(runes)); err != nil {
				return err
			}
		} else {
			if _, err := lb.WriteString(string(runes)); err != nil {
				return err
			}
			if _, err := lb.WriteString(padStr); err != nil {
				return err
			}
		}
	}
	if _, err := lb.WriteString(lineEnding); err != nil {
		return err
	}
	return nil
}

func (r *CompiledRenderer) encodeXML(ctx expr.EvalContext, v ir.Value) ([]byte, error) {
	lb := newLimitedBuffer(ctx, r.MaxBytes)
	if r.XMLDeclaration {
		if _, err := lb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`); err != nil {
			return nil, err
		}
		if r.Pretty {
			if err := lb.WriteByte('\n'); err != nil {
				return nil, err
			}
		}
	}
	if err := r.writeXMLElement(lb, r.XMLRoot, v, 0); err != nil {
		return nil, err
	}
	if lb.err != nil {
		return nil, lb.err
	}
	return lb.Bytes(), nil
}

func (r *CompiledRenderer) writeXMLElement(buf *limitedBuffer, tag string, v ir.Value, indent int) error {
	if buf.err != nil {
		return buf.err
	}
	if err := validateXMLName(tag); err != nil {
		return err
	}
	if r.Pretty {
		for i := 0; i < indent; i++ {
			buf.WriteString("  ")
		}
	}
	buf.WriteByte('<')
	buf.WriteString(tag)

	if v.Kind == ir.KindObject {
		// Emit @attr attributes in exact declaration order.
		var children []ir.Field
		var hasText bool
		var textVal ir.Value
		for _, f := range v.Fields {
			if strings.HasPrefix(f.Key, "@") && len(f.Key) > 1 {
				attrName := f.Key[1:]
				if err := validateXMLName(attrName); err != nil {
					return err
				}
				attrStr, err := f.Val.ScalarString()
				if err != nil {
					return err
				}
				buf.WriteByte(' ')
				buf.WriteString(attrName)
				buf.WriteString(`="`)
				_ = xml.EscapeText(buf, []byte(attrStr))
				buf.WriteByte('"')
			} else if f.Key == "#text" {
				hasText = true
				textVal = f.Val
			} else {
				children = append(children, f)
			}
		}
		if !hasText && len(children) == 0 {
			buf.WriteString("/>")
			if r.Pretty {
				buf.WriteByte('\n')
			}
			return nil
		}
		buf.WriteByte('>')
		if hasText && len(children) == 0 {
			s, err := textVal.ScalarString()
			if err != nil {
				return err
			}
			_ = xml.EscapeText(buf, []byte(s))
			buf.WriteString("</")
			buf.WriteString(tag)
			buf.WriteByte('>')
			if r.Pretty {
				buf.WriteByte('\n')
			}
			return nil
		}
		if r.Pretty {
			buf.WriteByte('\n')
		}
		if hasText {
			s, err := textVal.ScalarString()
			if err != nil {
				return err
			}
			_ = xml.EscapeText(buf, []byte(s))
		}
		for _, cf := range children {
			if cf.Val.Kind == ir.KindArray {
				// Repeat child tag per element unless key ends with plural & item_tag overrides,
				// using cf.Key directly as each repeated element tag (idiomatic XML!).
				for _, el := range cf.Val.Arr {
					if err := r.writeXMLElement(buf, cf.Key, el, indent+1); err != nil {
						return err
					}
				}
			} else {
				if err := r.writeXMLElement(buf, cf.Key, cf.Val, indent+1); err != nil {
					return err
				}
			}
		}
		if r.Pretty {
			for i := 0; i < indent; i++ {
				buf.WriteString("  ")
			}
		}
		buf.WriteString("</")
		buf.WriteString(tag)
		buf.WriteByte('>')
		if r.Pretty {
			buf.WriteByte('\n')
		}
		return nil
	}

	if v.Kind == ir.KindArray {
		if len(v.Arr) == 0 {
			buf.WriteString("/>")
			if r.Pretty {
				buf.WriteByte('\n')
			}
			return nil
		}
		buf.WriteByte('>')
		if r.Pretty {
			buf.WriteByte('\n')
		}
		for _, el := range v.Arr {
			if err := r.writeXMLElement(buf, r.XMLItemTag, el, indent+1); err != nil {
				return err
			}
		}
		if r.Pretty {
			for i := 0; i < indent; i++ {
				buf.WriteString("  ")
			}
		}
		buf.WriteString("</")
		buf.WriteString(tag)
		buf.WriteByte('>')
		if r.Pretty {
			buf.WriteByte('\n')
		}
		return nil
	}

	if v.Kind == ir.KindNull {
		buf.WriteString("/>")
		if r.Pretty {
			buf.WriteByte('\n')
		}
		return nil
	}

	buf.WriteByte('>')
	s, err := v.ScalarString()
	if err != nil {
		return err
	}
	_ = xml.EscapeText(buf, []byte(s))
	buf.WriteString("</")
	buf.WriteString(tag)
	buf.WriteByte('>')
	if r.Pretty {
		buf.WriteByte('\n')
	}
	return nil
}

func validateXMLTemplate(ct *CompiledTemplate) error {
	if ct == nil {
		return nil
	}
	if ct.mapSpec != nil {
		return validateXMLTemplate(ct.mapSpec.itemTmpl)
	}
	if ct.ifSpec != nil {
		if err := validateXMLTemplate(ct.ifSpec.thenTmpl); err != nil {
			return err
		}
		return validateXMLTemplate(ct.ifSpec.elseTmpl)
	}
	switch ct.kind {
	case ir.KindArray:
		for _, item := range ct.arrItems {
			if err := validateXMLTemplate(item); err != nil {
				return err
			}
		}
	case ir.KindObject:
		for _, f := range ct.objFields {
			if f.key != "#text" {
				if strings.HasPrefix(f.key, "@") {
					if len(f.key) <= 1 {
						return validateXMLName(f.key)
					}
					if err := validateXMLName(f.key[1:]); err != nil {
						return err
					}
				} else {
					if err := validateXMLName(f.key); err != nil {
						return err
					}
				}
			}
			if err := validateXMLTemplate(f.tmpl); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateXMLName(name string) error {
	if name == "" || name != strings.TrimSpace(name) {
		return fmt.Errorf("%w: invalid XML tag/attribute name %q", ErrInvalidTemplate, name)
	}
	colonCount := 0
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == ':' {
			colonCount++
			if colonCount > 1 || i == 0 || i == len(name)-1 {
				return fmt.Errorf("%w: invalid XML identifier %q", ErrInvalidTemplate, name)
			}
			continue
		}
		startOfPart := i == 0 || name[i-1] == ':'
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' ||
			(!startOfPart && ((c >= '0' && c <= '9') || c == '-' || c == '.'))
		if !ok {
			return fmt.Errorf("%w: invalid XML identifier %q", ErrInvalidTemplate, name)
		}
	}
	return nil
}

func encodeForm(ctx expr.EvalContext, v ir.Value, maxBytes int) ([]byte, error) {
	if v.Kind != ir.KindObject {
		return nil, fmt.Errorf("%w: form output requires an object value", ErrRender)
	}
	lb := newLimitedBuffer(ctx, maxBytes)
	first := true
	if err := flattenForm("", v, lb, &first); err != nil {
		return nil, err
	}
	return lb.Bytes(), nil
}

func flattenForm(prefix string, v ir.Value, lb *limitedBuffer, first *bool) error {
	switch v.Kind {
	case ir.KindObject:
		for _, f := range v.Fields {
			key := f.Key
			if prefix != "" {
				key = prefix + "." + f.Key
			}
			if err := flattenForm(key, f.Val, lb, first); err != nil {
				return err
			}
		}
	case ir.KindArray:
		for i, el := range v.Arr {
			key := fmt.Sprintf("%s[%d]", prefix, i)
			if err := flattenForm(key, el, lb, first); err != nil {
				return err
			}
		}
	case ir.KindNull:
		if !*first {
			if err := lb.WriteByte('&'); err != nil {
				return err
			}
		}
		*first = false
		if _, err := lb.WriteString(url.QueryEscape(prefix) + "="); err != nil {
			return err
		}
	default:
		s, err := v.ScalarString()
		if err != nil {
			return err
		}
		if !*first {
			if err := lb.WriteByte('&'); err != nil {
				return err
			}
		}
		*first = false
		if _, err := lb.WriteString(url.QueryEscape(prefix) + "=" + url.QueryEscape(s)); err != nil {
			return err
		}
	}
	return nil
}
