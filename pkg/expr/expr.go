package expr

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dnoe/maplint/pkg/decimal"
	"github.com/dnoe/maplint/pkg/dict"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
)

const (
	MaxExprLen      = 1024
	MaxCallDepth    = 12
	MaxOutputStrLen = 256 * 1024
	MaxPadWidth     = 4096
)

var (
	ErrInvalidExpr = errors.New("invalid mapping expression")
	ErrEval        = errors.New("expression evaluation error")
	ErrBudgetBytes = errors.New("output byte budget exceeded")
)

// EvalBudget tracks cumulative execution steps, context cancellation, materialized allocations, and rendered output bytes.
type EvalBudget struct {
	Ctx            context.Context
	MaxNodes       int
	Nodes          int
	MaxOutputBytes int
	OutputBytes    int
	AllocBytes     int
	dispatchMax    int
	dispatchAlloc  int
}

// BeginDispatch resets the per-dispatch materialized byte counter and cap.
func (b *EvalBudget) BeginDispatch(maxBytes int) {
	if b == nil {
		return
	}
	b.dispatchMax = maxBytes
	b.dispatchAlloc = 0
}

// EndDispatch clears the per-dispatch materialized byte cap.
func (b *EvalBudget) EndDispatch() {
	if b == nil {
		return
	}
	b.dispatchMax = 0
	b.dispatchAlloc = 0
}

// AllocBytesSnapshot returns cumulative materialized AST/expression bytes charged so far.
func (b *EvalBudget) AllocBytesSnapshot() int {
	if b == nil {
		return 0
	}
	return b.AllocBytes
}

// RemainingAllocBytes returns the remaining materialized byte allowance across global and per-dispatch caps.
func (b *EvalBudget) RemainingAllocBytes() int {
	if b == nil {
		return 1 << 30
	}
	rem := 1 << 30
	if b.MaxOutputBytes > 0 {
		r := b.MaxOutputBytes - b.AllocBytes
		if r < 0 {
			r = 0
		}
		if r < rem {
			rem = r
		}
	}
	if b.dispatchMax > 0 {
		r := b.dispatchMax - b.dispatchAlloc
		if r < 0 {
			r = 0
		}
		if r < rem {
			rem = r
		}
	}
	return rem
}

// AddAllocBytes accounts for n materialized AST/string bytes and fails fast if MaxOutputBytes or dispatch cap is exceeded.
func (b *EvalBudget) AddAllocBytes(n int) error {
	if b == nil || n <= 0 {
		return nil
	}
	b.AllocBytes += n
	b.dispatchAlloc += n
	if b.dispatchMax > 0 && b.dispatchAlloc > b.dispatchMax {
		return fmt.Errorf("%w: %w (%d bytes)", ErrEval, ErrBudgetBytes, b.dispatchMax)
	}
	if b.MaxOutputBytes > 0 && b.AllocBytes > b.MaxOutputBytes {
		return fmt.Errorf("%w: %w (%d bytes)", ErrEval, ErrBudgetBytes, b.MaxOutputBytes)
	}
	return nil
}

// Step increments the evaluation counter and enforces context deadlines and node budgets.
func (b *EvalBudget) Step() error {
	if b == nil {
		return nil
	}
	b.Nodes++
	if b.Ctx != nil && (b.Nodes&63 == 0 || b.Nodes == 1) {
		if err := b.Ctx.Err(); err != nil {
			return fmt.Errorf("%w: evaluation canceled: %v", ErrEval, err)
		}
	}
	if b.MaxNodes > 0 && b.Nodes > b.MaxNodes {
		return fmt.Errorf("%w: evaluation step budget exceeded (%d)", ErrEval, b.MaxNodes)
	}
	return nil
}

// AddBytes accounts for n output bytes and fails if MaxOutputBytes is exceeded.
func (b *EvalBudget) AddBytes(n int) error {
	if b == nil || n <= 0 {
		return nil
	}
	b.OutputBytes += n
	if b.MaxOutputBytes > 0 && b.OutputBytes > b.MaxOutputBytes {
		return fmt.Errorf("%w: total output exceeds %d bytes", ErrEval, b.MaxOutputBytes)
	}
	return nil
}

// RemainingBytes returns remaining output byte allowance, or defaultCap if smaller / unbounded.
func (b *EvalBudget) RemainingBytes(defaultCap int) int {
	if b == nil || b.MaxOutputBytes <= 0 {
		return defaultCap
	}
	rem := b.MaxOutputBytes - b.OutputBytes
	if rem < 0 {
		return 0
	}
	if defaultCap > 0 && defaultCap < rem {
		return defaultCap
	}
	return rem
}

// EvalContext supplies scope variables, crosswalk dictionaries, deterministic clock override, and shared DoS budget.
type EvalContext struct {
	Scope  jsonpath.Scope
	Dicts  dict.Catalog
	Now    func() time.Time
	Budget *EvalBudget
}

// CompiledString represents either a literal string, a single whole-value "${expr}" preserving exact IR type,
// or a multi-segment interpolated string.
type CompiledString struct {
	raw        string
	singleExpr astNode
	segments   []segment
}

type segment struct {
	literal string
	expr    astNode
}

type astNode interface {
	eval(ctx EvalContext) (ir.Value, error)
}

type literalNode struct {
	val ir.Value
}

func (n literalNode) eval(_ EvalContext) (ir.Value, error) {
	return n.val, nil
}

type pathNode struct {
	path jsonpath.CompiledPath
}

func (n pathNode) eval(ctx EvalContext) (ir.Value, error) {
	if err := ctx.Budget.Step(); err != nil {
		return ir.Value{}, err
	}
	if n.path.HasWildcard() {
		matches, exceeded := n.path.EvalAllBounded(ctx.Scope, jsonpath.MaxWildcardMatches)
		if exceeded {
			return ir.Value{}, fmt.Errorf("%w: wildcard match count exceeds %d", ErrEval, jsonpath.MaxWildcardMatches)
		}
		return ir.Array(matches), nil
	}
	v, ok := n.path.EvalSingle(ctx.Scope)
	if !ok {
		return ir.Null(), nil
	}
	return v, nil
}

type memberNode struct {
	target astNode
	field  string
}

func (n memberNode) eval(ctx EvalContext) (ir.Value, error) {
	base, err := n.target.eval(ctx)
	if err != nil {
		return ir.Value{}, err
	}
	if base.Kind == ir.KindNull {
		return ir.Null(), nil
	}
	v, ok := base.Get(n.field)
	if !ok {
		return ir.Null(), nil
	}
	return v, nil
}

type callNode struct {
	name string
	args []astNode
}

// CompileString compiles a string field/template expression containing 0 or more "${...}" blocks.
func CompileString(raw string) (CompiledString, error) {
	if !strings.Contains(raw, "${") {
		return CompiledString{raw: raw}, nil
	}
	segs, wholeOnly, err := splitInterpolations(raw)
	if err != nil {
		return CompiledString{}, err
	}
	if wholeOnly && len(segs) == 1 && segs[0].expr != nil {
		return CompiledString{raw: raw, singleExpr: segs[0].expr}, nil
	}
	return CompiledString{raw: raw, segments: segs}, nil
}

func (cs CompiledString) Eval(ctx EvalContext) (ir.Value, error) {
	if err := ctx.Budget.Step(); err != nil {
		return ir.Value{}, err
	}
	if cs.singleExpr != nil {
		v, err := cs.singleExpr.eval(ctx)
		if err != nil {
			return ir.Value{}, err
		}
		if v.Kind == ir.KindString && len(v.Str) > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: string result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		return v, nil
	}
	if len(cs.segments) == 0 {
		return ir.String(cs.raw), nil
	}
	var b strings.Builder
	for _, seg := range cs.segments {
		if seg.expr == nil {
			if b.Len()+len(seg.literal) > MaxOutputStrLen {
				return ir.Value{}, fmt.Errorf("%w: interpolated string exceeds %d bytes", ErrEval, MaxOutputStrLen)
			}
			if err := ctx.Budget.AddAllocBytes(len(seg.literal)); err != nil {
				return ir.Value{}, err
			}
			b.WriteString(seg.literal)
		} else {
			v, err := seg.expr.eval(ctx)
			if err != nil {
				return ir.Value{}, err
			}
			s, err := v.ScalarString()
			if err != nil {
				return ir.Value{}, err
			}
			if b.Len()+len(s) > MaxOutputStrLen {
				return ir.Value{}, fmt.Errorf("%w: interpolated string exceeds %d bytes", ErrEval, MaxOutputStrLen)
			}
			if err := ctx.Budget.AddAllocBytes(len(s)); err != nil {
				return ir.Value{}, err
			}
			b.WriteString(s)
		}
	}
	return ir.String(b.String()), nil
}

func (cs CompiledString) EvalString(ctx EvalContext) (string, error) {
	v, err := cs.Eval(ctx)
	if err != nil {
		return "", err
	}
	return v.ScalarString()
}

func splitInterpolations(raw string) ([]segment, bool, error) {
	var segs []segment
	i := 0
	for i < len(raw) {
		idx := strings.Index(raw[i:], "${")
		if idx < 0 {
			segs = append(segs, segment{literal: raw[i:]})
			break
		}
		if idx > 0 {
			segs = append(segs, segment{literal: raw[i : i+idx]})
		}
		exprStart := i + idx + 2
		exprEnd, err := findClosingBrace(raw, exprStart)
		if err != nil {
			return nil, false, err
		}
		inner := strings.TrimSpace(raw[exprStart:exprEnd])
		if inner == "" || len(inner) > MaxExprLen {
			return nil, false, fmt.Errorf("%w: empty or overly long '${...}' expression", ErrInvalidExpr)
		}
		node, err := parseExpr(inner)
		if err != nil {
			return nil, false, err
		}
		segs = append(segs, segment{expr: node})
		i = exprEnd + 1
	}
	wholeOnly := len(segs) == 1 && segs[0].expr != nil && strings.HasPrefix(raw, "${") && strings.HasSuffix(raw, "}")
	return segs, wholeOnly, nil
}

func findClosingBrace(s string, start int) (int, error) {
	depth := 1
	inSingle := false
	inDouble := false
	esc := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("%w: unclosed '${' in %q", ErrInvalidExpr, s)
}

type parser struct {
	src string
	pos int
}

func parseExpr(src string) (astNode, error) {
	p := &parser{src: src}
	n, err := p.parseValue(0)
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.pos != len(p.src) {
		return nil, fmt.Errorf("%w: unexpected trailing tokens %q in %q", ErrInvalidExpr, p.src[p.pos:], src)
	}
	return n, nil
}

func (p *parser) skipWS() {
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			p.pos++
		} else {
			break
		}
	}
}

func (p *parser) parseValue(depth int) (astNode, error) {
	if depth > MaxCallDepth {
		return nil, fmt.Errorf("%w: expression nesting exceeds %d", ErrInvalidExpr, MaxCallDepth)
	}
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("%w: unexpected end of expression", ErrInvalidExpr)
	}
	var node astNode
	var err error
	c := p.src[p.pos]
	switch {
	case c == '$':
		node, err = p.parsePath()
	case c == '\'' || c == '"':
		node, err = p.parseStringLiteral()
	case (c >= '0' && c <= '9') || (c == '-' && p.pos+1 < len(p.src) && p.src[p.pos+1] >= '0' && p.src[p.pos+1] <= '9'):
		node, err = p.parseNumberLiteral()
	case isIdentStart(c):
		node, err = p.parseIdentOrCall(depth)
	default:
		return nil, fmt.Errorf("%w: unexpected token starting at %q", ErrInvalidExpr, p.src[p.pos:])
	}
	if err != nil {
		return nil, err
	}

	// Postfix `.field` projection (e.g., `lookup('partners', $.sender_isa_id).erp_id`)
	if _, isLit := node.(literalNode); !isLit {
		for {
			p.skipWS()
			if p.pos < len(p.src) && p.src[p.pos] == '.' {
				p.pos++
				start := p.pos
				for p.pos < len(p.src) && (isIdentContinue(p.src[p.pos]) || p.src[p.pos] == '-') {
					p.pos++
				}
				if p.pos == start {
					return nil, fmt.Errorf("%w: expected field name after '.'", ErrInvalidExpr)
				}
				node = memberNode{target: node, field: p.src[start:p.pos]}
				continue
			}
			break
		}
	}
	return node, nil
}

func (p *parser) parsePath() (astNode, error) {
	start := p.pos
	inBracketQuote := byte(0)
	esc := false
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if inBracketQuote != 0 {
			p.pos++
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == inBracketQuote {
				inBracketQuote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			inBracketQuote = c
			p.pos++
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == ')' {
			break
		}
		p.pos++
	}
	rawPath := p.src[start:p.pos]
	cp, err := jsonpath.Compile(rawPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidExpr, err)
	}
	return pathNode{path: cp}, nil
}

func (p *parser) parseStringLiteral() (astNode, error) {
	quote := p.src[p.pos]
	p.pos++
	var b strings.Builder
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		p.pos++
		if c == '\\' {
			if p.pos >= len(p.src) {
				return nil, fmt.Errorf("%w: unfinished escape in string literal", ErrInvalidExpr)
			}
			esc := p.src[p.pos]
			p.pos++
			switch esc {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '\\':
				b.WriteByte('\\')
			case '\'':
				b.WriteByte('\'')
			case '"':
				b.WriteByte('"')
			default:
				b.WriteByte(esc)
			}
			continue
		}
		if c == quote {
			return literalNode{val: ir.String(b.String())}, nil
		}
		b.WriteByte(c)
	}
	return nil, fmt.Errorf("%w: unclosed string literal", ErrInvalidExpr)
}

func (p *parser) parseNumberLiteral() (astNode, error) {
	start := p.pos
	if p.src[p.pos] == '-' {
		p.pos++
	}
	for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
		p.pos++
	}
	// Only consume '.' when followed by fractional digits so trailing dots fail validation.
	if p.pos < len(p.src) && p.src[p.pos] == '.' && p.pos+1 < len(p.src) && p.src[p.pos+1] >= '0' && p.src[p.pos+1] <= '9' {
		p.pos++
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	}
	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			p.pos++
		}
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	}
	raw := p.src[start:p.pos]
	numVal, err := ir.Number(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid numeric literal %q: %v", ErrInvalidExpr, raw, err)
	}
	return literalNode{val: numVal}, nil
}

func (p *parser) parseIdentOrCall(depth int) (astNode, error) {
	start := p.pos
	for p.pos < len(p.src) && isIdentContinue(p.src[p.pos]) {
		p.pos++
	}
	ident := p.src[start:p.pos]
	p.skipWS()
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		switch ident {
		case "true":
			return literalNode{val: ir.Bool(true)}, nil
		case "false":
			return literalNode{val: ir.Bool(false)}, nil
		case "null":
			return literalNode{val: ir.Null()}, nil
		default:
			return nil, fmt.Errorf("%w: unknown bare identifier %q (paths must start with '$')", ErrInvalidExpr, ident)
		}
	}
	p.pos++ // consume '('
	args := make([]astNode, 0, 3)
	p.skipWS()
	if p.pos < len(p.src) && p.src[p.pos] == ')' {
		p.pos++
	} else {
		for {
			arg, err := p.parseValue(depth + 1)
			if err != nil {
				return nil, err
			}
			args = append(args, arg)
			p.skipWS()
			if p.pos >= len(p.src) {
				return nil, fmt.Errorf("%w: unclosed '(' in call to %s", ErrInvalidExpr, ident)
			}
			if p.src[p.pos] == ')' {
				p.pos++
				break
			}
			if p.src[p.pos] != ',' {
				return nil, fmt.Errorf("%w: expected ',' or ')' in call to %s", ErrInvalidExpr, ident)
			}
			p.pos++
		}
	}
	if err := validateFunctionSignature(ident, len(args)); err != nil {
		return nil, err
	}
	return callNode{name: ident, args: args}, nil
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentContinue(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

type fnArity struct {
	min int
	max int // -1 for variadic
}

var builtinRegistry = map[string]fnArity{
	"coalesce":        {1, 16},
	"default":         {2, 2},
	"if":              {3, 3},
	"eq":              {2, 2},
	"neq":             {2, 2},
	"gt":              {2, 2},
	"gte":             {2, 2},
	"lt":              {2, 2},
	"lte":             {2, 2},
	"not":             {1, 1},
	"exists":          {1, 1},
	"is_empty":        {1, 1},
	"concat":          {1, 16},
	"upper":           {1, 1},
	"lower":           {1, 1},
	"trim":            {1, 1},
	"pad_left":        {3, 3},
	"pad_right":       {3, 3},
	"substr":          {2, 3},
	"replace":         {3, 3},
	"split_part":      {3, 3},
	"len":             {1, 1},
	"str":             {1, 1},
	"int":             {1, 1},
	"dec_add":         {2, 2},
	"dec_sub":         {2, 2},
	"dec_mul":         {2, 2},
	"dec_div":         {3, 4},
	"dec_round":       {2, 3},
	"dec_fmt":         {2, 3},
	"dec_to_cents":    {1, 2},
	"cents_to_dec":    {1, 1},
	"to_minor":        {2, 3},
	"from_minor":      {2, 2},
	"dec_abs":         {1, 1},
	"date_fmt":        {3, 3},
	"now_fmt":         {1, 1},
	"sha256_hex":      {1, 1},
	"hmac_sha256_hex": {2, 2},
	"base64_enc":      {1, 1},
	"lookup":          {2, 3},
	"lookup_or":       {3, 4},
	"lookup_pass":     {2, 2},
}

func validateFunctionSignature(name string, argc int) error {
	spec, ok := builtinRegistry[name]
	if !ok {
		return fmt.Errorf("%w: unknown function %q", ErrInvalidExpr, name)
	}
	if argc < spec.min || (spec.max >= 0 && argc > spec.max) {
		return fmt.Errorf("%w: function %s expects %d..%d args (got %d)", ErrInvalidExpr, name, spec.min, spec.max, argc)
	}
	return nil
}

func (c callNode) eval(ctx EvalContext) (ir.Value, error) {
	if err := ctx.Budget.Step(); err != nil {
		return ir.Value{}, err
	}
	// Lazy-evaluated control-flow builtins first
	switch c.name {
	case "coalesce", "default":
		for i, a := range c.args {
			v, err := a.eval(ctx)
			if err != nil {
				return ir.Value{}, err
			}
			if i == len(c.args)-1 {
				return v, nil
			}
			if v.Kind != ir.KindNull && !(v.Kind == ir.KindString && v.Str == "") {
				return v, nil
			}
		}
		return ir.Null(), nil
	case "if":
		cond, err := c.args[0].eval(ctx)
		if err != nil {
			return ir.Value{}, err
		}
		if IsTruthy(cond) {
			return c.args[1].eval(ctx)
		}
		return c.args[2].eval(ctx)
	case "exists":
		if pn, ok := c.args[0].(pathNode); ok {
			v, found := pn.path.EvalSingle(ctx.Scope)
			return ir.Bool(found && v.Kind != ir.KindNull), nil
		}
		v, err := c.args[0].eval(ctx)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.Bool(v.Kind != ir.KindNull), nil
	}

	vals := make([]ir.Value, len(c.args))
	for i, a := range c.args {
		v, err := a.eval(ctx)
		if err != nil {
			return ir.Value{}, err
		}
		vals[i] = v
	}

	switch c.name {
	case "eq":
		return ir.Bool(ir.Equal(vals[0], vals[1])), nil
	case "neq":
		return ir.Bool(!ir.Equal(vals[0], vals[1])), nil
	case "gt", "gte", "lt", "lte":
		r0, err0 := decimal.Parse(vals[0].ToScalarAny())
		r1, err1 := decimal.Parse(vals[1].ToScalarAny())
		if err0 != nil || err1 != nil {
			return ir.Bool(false), nil
		}
		cmp := r0.Cmp(r1)
		switch c.name {
		case "gt":
			return ir.Bool(cmp > 0), nil
		case "gte":
			return ir.Bool(cmp >= 0), nil
		case "lt":
			return ir.Bool(cmp < 0), nil
		default:
			return ir.Bool(cmp <= 0), nil
		}
	case "not":
		return ir.Bool(!IsTruthy(vals[0])), nil
	case "is_empty":
		return ir.Bool(isEmpty(vals[0])), nil
	case "concat":
		var b strings.Builder
		for _, v := range vals {
			s, err := v.ScalarString()
			if err != nil {
				return ir.Value{}, err
			}
			if b.Len()+len(s) > MaxOutputStrLen {
				return ir.Value{}, fmt.Errorf("%w: concat result exceeds %d bytes", ErrEval, MaxOutputStrLen)
			}
			if err := ctx.Budget.AddAllocBytes(len(s)); err != nil {
				return ir.Value{}, err
			}
			b.WriteString(s)
		}
		return ir.String(b.String()), nil
	case "upper":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		if len(s) > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: upper result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		if err := ctx.Budget.AddAllocBytes(len(s)); err != nil {
			return ir.Value{}, err
		}
		out := strings.ToUpper(s)
		if len(out) > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: upper result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		if len(out) > len(s) {
			if err := ctx.Budget.AddAllocBytes(len(out) - len(s)); err != nil {
				return ir.Value{}, err
			}
		}
		return ir.String(out), nil
	case "lower":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		if len(s) > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: lower result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		if err := ctx.Budget.AddAllocBytes(len(s)); err != nil {
			return ir.Value{}, err
		}
		out := strings.ToLower(s)
		if len(out) > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: lower result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		if len(out) > len(s) {
			if err := ctx.Budget.AddAllocBytes(len(out) - len(s)); err != nil {
				return ir.Value{}, err
			}
		}
		return ir.String(out), nil
	case "trim":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		return ir.String(strings.TrimSpace(s)), nil
	case "pad_left", "pad_right":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		width, err := toBoundedInt(vals[1], 0, MaxPadWidth)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: pad width: %v", ErrEval, err)
		}
		padCh, err := vals[2].ScalarString()
		if err != nil || padCh == "" {
			return ir.Value{}, fmt.Errorf("%w: pad character must be non-empty", ErrEval)
		}
		padRune, _ := utf8.DecodeRuneInString(padCh)
		runeLen := utf8.RuneCountInString(s)
		if runeLen >= width {
			return ir.String(s), nil
		}
		padUnitLen := utf8.RuneLen(padRune)
		if padUnitLen <= 0 {
			padUnitLen = 1
		}
		finalLen := int64(len(s)) + int64(width-runeLen)*int64(padUnitLen)
		if finalLen > int64(MaxOutputStrLen) {
			return ir.Value{}, fmt.Errorf("%w: padded string exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		if err := ctx.Budget.AddAllocBytes(int(finalLen)); err != nil {
			return ir.Value{}, err
		}
		padStr := strings.Repeat(string(padRune), width-runeLen)
		if c.name == "pad_left" {
			return ir.String(padStr + s), nil
		}
		return ir.String(s + padStr), nil
	case "substr":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		runes := []rune(s)
		start, err := toBoundedInt(vals[1], 0, MaxOutputStrLen)
		if err != nil {
			return ir.Value{}, err
		}
		if start >= len(runes) {
			return ir.String(""), nil
		}
		if len(vals) == 2 {
			return ir.String(string(runes[start:])), nil
		}
		length, err := toBoundedInt(vals[2], 0, MaxOutputStrLen)
		if err != nil {
			return ir.Value{}, err
		}
		end := start + length
		if end > len(runes) {
			end = len(runes)
		}
		return ir.String(string(runes[start:end])), nil
	case "replace":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		oldS, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		newS, err := vals[2].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		if int64(len(s)) > int64(MaxOutputStrLen) {
			return ir.Value{}, fmt.Errorf("%w: replace input exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		var estOut int64
		if oldS == "" {
			slots := int64(utf8.RuneCountInString(s)) + 1
			if int64(len(newS)) > 0 && slots > int64(MaxOutputStrLen)/int64(len(newS))+1 {
				return ir.Value{}, fmt.Errorf("%w: replace result exceeds %d bytes", ErrEval, MaxOutputStrLen)
			}
			estOut = int64(len(s)) + slots*int64(len(newS))
			if estOut > int64(MaxOutputStrLen) {
				return ir.Value{}, fmt.Errorf("%w: replace result exceeds %d bytes", ErrEval, MaxOutputStrLen)
			}
		} else if len(newS) > len(oldS) {
			count := int64(strings.Count(s, oldS))
			growth := count * int64(len(newS)-len(oldS))
			if growth > int64(MaxOutputStrLen)-int64(len(s)) {
				return ir.Value{}, fmt.Errorf("%w: replace result exceeds %d bytes", ErrEval, MaxOutputStrLen)
			}
			estOut = int64(len(s)) + growth
		} else if strings.Contains(s, oldS) {
			estOut = int64(len(s))
		}
		if err := ctx.Budget.AddAllocBytes(int(estOut)); err != nil {
			return ir.Value{}, err
		}
		res := strings.ReplaceAll(s, oldS, newS)
		if len(res) > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: replace result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		return ir.String(res), nil
	case "split_part":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		sep, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		idx, err := toBoundedInt(vals[2], 0, 10000)
		if err != nil {
			return ir.Value{}, err
		}
		if sep == "" {
			cur := 0
			for i := 0; i < len(s); {
				_, size := utf8.DecodeRuneInString(s[i:])
				if cur == idx {
					return ir.String(s[i : i+size]), nil
				}
				cur++
				i += size
			}
			return ir.String(""), nil
		}
		parts := strings.SplitN(s, sep, idx+2)
		if idx < 0 || idx >= len(parts) {
			return ir.String(""), nil
		}
		return ir.String(parts[idx]), nil
	case "len":
		switch vals[0].Kind {
		case ir.KindNull:
			return ir.MustInt64(0), nil
		case ir.KindArray:
			return ir.MustInt64(int64(len(vals[0].Arr))), nil
		case ir.KindObject:
			return ir.MustInt64(int64(len(vals[0].Fields))), nil
		case ir.KindString:
			return ir.MustInt64(int64(utf8.RuneCountInString(vals[0].Str))), nil
		default:
			s, _ := vals[0].ScalarString()
			return ir.MustInt64(int64(len(s))), nil
		}
	case "str":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		return ir.String(s), nil
	case "int":
		r, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: int(): %v", ErrEval, err)
		}
		bi, err := decimal.RoundToInt(r, decimal.RoundTrunc)
		if err != nil {
			return ir.Value{}, err
		}
		if bi.BitLen() > decimal.MaxBigIntBits {
			return ir.Value{}, fmt.Errorf("%w: integer result exceeds %d bits", decimal.ErrNumberTooLarge, decimal.MaxBigIntBits)
		}
		numVal, err := ir.Number(bi.String())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: int(): %v", decimal.ErrNumberTooLarge, err)
		}
		return numVal, nil
	case "dec_add", "dec_sub", "dec_mul":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: %s arg1: %v", ErrEval, c.name, err)
		}
		b, err := decimal.Parse(vals[1].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: %s arg2: %v", ErrEval, c.name, err)
		}
		if err := decimal.ValidateRat(a); err != nil {
			return ir.Value{}, err
		}
		if err := decimal.ValidateRat(b); err != nil {
			return ir.Value{}, err
		}
		var res *big.Rat
		switch c.name {
		case "dec_add":
			res = decimal.Add(a, b)
		case "dec_sub":
			res = decimal.Sub(a, b)
		default:
			res = decimal.Mul(a, b)
		}
		if err := decimal.ValidateRat(res); err != nil {
			return ir.Value{}, err
		}
		num, err := decimal.FormatNormalized(res, decimal.MaxScale)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.Value{Kind: ir.KindNumber, Num: num}, nil
	case "dec_div":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_div arg1: %v", ErrEval, err)
		}
		b, err := decimal.Parse(vals[1].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_div arg2: %v", ErrEval, err)
		}
		scale, err := toBoundedInt(vals[2], 0, decimal.MaxScale)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_div scale: %v", ErrEval, err)
		}
		mode := decimal.RoundHalfUp
		if len(vals) == 4 {
			var mErr error
			mode, mErr = vals[3].ScalarString()
			if mErr != nil {
				return ir.Value{}, fmt.Errorf("%w: dec_div mode: %v", ErrEval, mErr)
			}
		}
		quo, err := decimal.Div(a, b)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: %v", ErrEval, err)
		}
		rounded, err := decimal.Round(quo, scale, mode)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: %v", ErrEval, err)
		}
		num, err := decimal.FormatNormalized(rounded, scale)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.Value{Kind: ir.KindNumber, Num: num}, nil
	case "dec_round":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_round: %v", ErrEval, err)
		}
		scale, err := toBoundedInt(vals[1], 0, decimal.MaxScale)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_round scale: %v", ErrEval, err)
		}
		mode := decimal.RoundHalfUp
		if len(vals) == 3 {
			var mErr error
			mode, mErr = vals[2].ScalarString()
			if mErr != nil {
				return ir.Value{}, fmt.Errorf("%w: %s mode: %v", ErrEval, c.name, mErr)
			}
		}
		rounded, err := decimal.Round(a, scale, mode)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: %v", ErrEval, err)
		}
		num, err := decimal.FormatNormalized(rounded, scale)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.Value{Kind: ir.KindNumber, Num: num}, nil
	case "dec_fmt":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_fmt: %v", ErrEval, err)
		}
		scale, err := toBoundedInt(vals[1], 0, decimal.MaxScale)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_fmt scale: %v", ErrEval, err)
		}
		mode := decimal.RoundHalfUp
		if len(vals) == 3 {
			var mErr error
			mode, mErr = vals[2].ScalarString()
			if mErr != nil {
				return ir.Value{}, fmt.Errorf("%w: %s mode: %v", ErrEval, c.name, mErr)
			}
		}
		s, err := decimal.FormatFixed(a, scale, mode)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: %v", ErrEval, err)
		}
		return ir.String(s), nil
	case "dec_to_cents":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_to_cents: %v", ErrEval, err)
		}
		mode := decimal.RoundHalfUp
		if len(vals) == 2 {
			var mErr error
			mode, mErr = vals[1].ScalarString()
			if mErr != nil {
				return ir.Value{}, fmt.Errorf("%w: dec_to_cents mode: %v", ErrEval, mErr)
			}
		}
		cents, err := decimal.ToMinorUnits(a, 2, mode)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_to_cents: %v", ErrEval, err)
		}
		return ir.MustInt64(cents), nil
	case "cents_to_dec":
		cVal, err := toInt64Exact(vals[0])
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: cents_to_dec: %v", ErrEval, err)
		}
		s, err := decimal.FromMinorUnits(cVal, 2)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.String(s), nil
	case "to_minor":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: to_minor: %v", ErrEval, err)
		}
		scale, err := toBoundedInt(vals[1], 0, decimal.MaxScale)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: to_minor scale: %v", ErrEval, err)
		}
		mode := decimal.RoundHalfUp
		if len(vals) == 3 {
			var mErr error
			mode, mErr = vals[2].ScalarString()
			if mErr != nil {
				return ir.Value{}, fmt.Errorf("%w: to_minor mode: %v", ErrEval, mErr)
			}
		}
		minor, err := decimal.ToMinorUnits(a, scale, mode)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.MustInt64(minor), nil
	case "from_minor":
		mVal, err := toInt64Exact(vals[0])
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: from_minor: %v", ErrEval, err)
		}
		scale, err := toBoundedInt(vals[1], 0, decimal.MaxScale)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: from_minor scale: %v", ErrEval, err)
		}
		s, err := decimal.FromMinorUnits(mVal, scale)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.String(s), nil
	case "dec_abs":
		a, err := decimal.Parse(vals[0].ToScalarAny())
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: dec_abs: %v", ErrEval, err)
		}
		num, err := decimal.FormatNormalized(decimal.Abs(a), decimal.MaxScale)
		if err != nil {
			return ir.Value{}, err
		}
		return ir.Value{Kind: ir.KindNumber, Num: num}, nil
	case "date_fmt":
		rawVal, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		inSpec, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: date_fmt input spec: %v", ErrEval, err)
		}
		outSpec, err := vals[2].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: date_fmt output spec: %v", ErrEval, err)
		}
		if strings.TrimSpace(rawVal) == "" {
			if err := validateDateSpec(inSpec); err != nil {
				return ir.Value{}, fmt.Errorf("%w: date_fmt: %v", ErrEval, err)
			}
			if err := validateDateSpec(outSpec); err != nil {
				return ir.Value{}, fmt.Errorf("%w: date_fmt: %v", ErrEval, err)
			}
			return ir.String(""), nil
		}
		formatted, err := formatDate(strings.TrimSpace(rawVal), inSpec, outSpec)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: date_fmt: %v", ErrEval, err)
		}
		return ir.String(formatted), nil
	case "now_fmt":
		outSpec, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: now_fmt output spec: %v", ErrEval, err)
		}
		now := time.Now().UTC()
		if ctx.Now != nil {
			now = ctx.Now().UTC()
		}
		formatted, err := renderTime(now, outSpec)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: now_fmt: %v", ErrEval, err)
		}
		return ir.String(formatted), nil
	case "sha256_hex":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		sum := sha256.Sum256([]byte(s))
		return ir.String(hex.EncodeToString(sum[:])), nil
	case "hmac_sha256_hex":
		key, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		msg, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		mac := hmac.New(sha256.New, []byte(key))
		_, _ = mac.Write([]byte(msg))
		return ir.String(hex.EncodeToString(mac.Sum(nil))), nil
	case "base64_enc":
		s, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		encLen := base64.StdEncoding.EncodedLen(len(s))
		if encLen > MaxOutputStrLen {
			return ir.Value{}, fmt.Errorf("%w: base64_enc result exceeds %d bytes", ErrEval, MaxOutputStrLen)
		}
		if err := ctx.Budget.AddAllocBytes(encLen); err != nil {
			return ir.Value{}, err
		}
		return ir.String(base64.StdEncoding.EncodeToString([]byte(s))), nil
	case "lookup":
		tbl, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: lookup table: %v", ErrEval, err)
		}
		field := ""
		if len(vals) == 3 {
			field, err = vals[2].ScalarString()
			if err != nil {
				return ir.Value{}, fmt.Errorf("%w: lookup field: %v", ErrEval, err)
			}
		}
		if vals[1].Kind == ir.KindNull {
			return ir.Value{}, &dict.UnmappedKeyError{Table: tbl, Key: "<null>", Field: field}
		}
		key, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: lookup key: %v", ErrEval, err)
		}
		return ctx.Dicts.LookupStrict(tbl, key, field)
	case "lookup_or":
		tbl, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: lookup_or table: %v", ErrEval, err)
		}
		fallback := vals[2]
		field := ""
		if len(vals) == 4 {
			field, err = vals[3].ScalarString()
			if err != nil {
				return ir.Value{}, fmt.Errorf("%w: lookup_or field: %v", ErrEval, err)
			}
		}
		if vals[1].Kind == ir.KindNull {
			return fallback, nil
		}
		key, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: lookup_or key: %v", ErrEval, err)
		}
		return ctx.Dicts.LookupOr(tbl, key, fallback, field), nil
	case "lookup_pass":
		if vals[1].Kind == ir.KindNull {
			return ir.Null(), nil
		}
		tbl, err := vals[0].ScalarString()
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: lookup_pass table: %v", ErrEval, err)
		}
		key, err := vals[1].ScalarString()
		if err != nil {
			return ir.Value{}, err
		}
		return ctx.Dicts.LookupPass(tbl, key), nil
	default:
		return ir.Value{}, fmt.Errorf("%w: unhandled function %q", ErrEval, c.name)
	}
}

// IsTruthy evaluates truthiness consistently across expressions and $if directives.
// Null, false, "", "false", numeric 0 / "0.00", empty arrays, and empty objects are false.
func IsTruthy(v ir.Value) bool {
	switch v.Kind {
	case ir.KindNull:
		return false
	case ir.KindBool:
		return v.Bool
	case ir.KindString:
		s := strings.TrimSpace(v.Str)
		if s == "" || strings.EqualFold(s, "false") {
			return false
		}
		if r, err := decimal.Parse(s); err == nil {
			return r.Sign() != 0
		}
		return true
	case ir.KindNumber:
		r, err := decimal.Parse(v.Num)
		return err == nil && r.Sign() != 0
	case ir.KindArray:
		return len(v.Arr) > 0
	case ir.KindObject:
		return len(v.Fields) > 0
	default:
		return false
	}
}

func isEmpty(v ir.Value) bool {
	switch v.Kind {
	case ir.KindNull:
		return true
	case ir.KindString:
		return strings.TrimSpace(v.Str) == ""
	case ir.KindArray:
		return len(v.Arr) == 0
	case ir.KindObject:
		return len(v.Fields) == 0
	default:
		return false
	}
}

func toInt64Exact(v ir.Value) (int64, error) {
	r, err := decimal.Parse(v.ToScalarAny())
	if err != nil {
		return 0, err
	}
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, errors.New("expected exact int64")
	}
	return r.Num().Int64(), nil
}

func toBoundedInt(v ir.Value, minV, maxV int) (int, error) {
	n, err := toInt64Exact(v)
	if err != nil {
		return 0, err
	}
	if n < int64(minV) || n > int64(maxV) {
		return 0, fmt.Errorf("value %d out of range [%d, %d]", n, minV, maxV)
	}
	return int(n), nil
}

var (
	dateProbe1 = time.Date(2025, 11, 23, 19, 47, 58, 123456000, time.FixedZone("TST", 3600))
	dateProbe2 = time.Date(2024, 3, 7, 9, 5, 4, 0, time.UTC)
)

func validateDateSpec(spec string) error {
	switch strings.ToUpper(strings.TrimSpace(spec)) {
	case "UNIX", "EPOCH", "UNIX_SEC", "UNIX_MS", "EPOCH_MS":
		return nil
	default:
		_, err := resolveDateLayout(spec)
		return err
	}
}

func resolveDateLayout(spec string) (string, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return "", errors.New("empty date format")
	}
	upper := strings.ToUpper(trimmed)
	switch upper {
	case "YYYYMMDD", "BASIC_DATE":
		return "20060102", nil
	case "YYMMDD":
		return "060102", nil
	case "YYYY-MM-DD", "ISO_DATE":
		return "2006-01-02", nil
	case "MM/DD/YYYY", "US_DATE":
		return "01/02/2006", nil
	case "DD/MM/YYYY", "EU_DATE":
		return "02/01/2006", nil
	case "HHMM":
		return "1504", nil
	case "HHMMSS":
		return "150405", nil
	case "RFC3339", "ISO8601":
		return time.RFC3339, nil
	}
	for _, bad := range []string{"YYYY", "YY", "MM", "DD", "HH", "%Y", "%M", "%D", "%H", "%S"} {
		if strings.Contains(upper, bad) {
			return "", fmt.Errorf("unsupported date format token %q", spec)
		}
	}
	if dateProbe1.Format(trimmed) == trimmed && dateProbe2.Format(trimmed) == trimmed {
		return "", fmt.Errorf("invalid date format layout %q", spec)
	}
	return trimmed, nil
}

func formatDate(raw, inSpec, outSpec string) (string, error) {
	var t time.Time
	var err error
	switch strings.ToUpper(strings.TrimSpace(inSpec)) {
	case "UNIX", "EPOCH", "UNIX_SEC":
		sec, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil {
			return "", parseErr
		}
		t = time.Unix(sec, 0).UTC()
	case "UNIX_MS", "EPOCH_MS":
		ms, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil {
			return "", parseErr
		}
		t = time.UnixMilli(ms).UTC()
	default:
		layout, lErr := resolveDateLayout(inSpec)
		if lErr != nil {
			return "", lErr
		}
		t, err = time.Parse(layout, raw)
		if err != nil {
			return "", err
		}
		t = t.UTC()
	}
	return renderTime(t, outSpec)
}

func renderTime(t time.Time, outSpec string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(outSpec)) {
	case "UNIX", "EPOCH", "UNIX_SEC":
		return strconv.FormatInt(t.Unix(), 10), nil
	case "UNIX_MS", "EPOCH_MS":
		sec := t.Unix()
		if sec > math.MaxInt64/1000 || sec < math.MinInt64/1000 {
			return "", fmt.Errorf("timestamp %d overflows int64 milliseconds", sec)
		}
		return strconv.FormatInt(t.UnixMilli(), 10), nil
	default:
		layout, err := resolveDateLayout(outSpec)
		if err != nil {
			return "", err
		}
		return t.Format(layout), nil
	}
}
