package match

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/dnoe/maplint/pkg/decimal"
	"github.com/dnoe/maplint/pkg/ir"
	"github.com/dnoe/maplint/pkg/jsonpath"
)

const (
	MaxASTDepth   = 8
	MaxPredicates = 128
	MaxRegexLen   = 256
	MaxSetValues  = 256
)

var ErrInvalidMatch = errors.New("invalid match expression")

// CompiledExpr is a validated, pre-compiled boolean predicate AST matching sievehook semantics.
type CompiledExpr struct {
	isAlwaysTrue bool

	all []*CompiledExpr
	any []*CompiledExpr
	not *CompiledExpr

	path   jsonpath.CompiledPath
	op     string
	val    ir.Value
	valRat *big.Rat
	vals   []ir.Value
	minVal ir.Value
	maxVal ir.Value
	minRat *big.Rat
	maxRat *big.Rat
	re     *regexp.Regexp
}

func AlwaysTrue() *CompiledExpr {
	return &CompiledExpr{isAlwaysTrue: true}
}

// Compile compiles an ir.Value representing a match object (`{"all": [...]}`, `{"path": "$.a", "op": "eq", "value": "850"}`).
// A null/empty value compiles to AlwaysTrue().
func Compile(v ir.Value) (*CompiledExpr, error) {
	if v.Kind == ir.KindNull || (v.Kind == ir.KindObject && len(v.Fields) == 0) {
		return AlwaysTrue(), nil
	}
	count := 0
	return compileNode(v, 0, &count)
}

func compileNode(v ir.Value, depth int, count *int) (*CompiledExpr, error) {
	if depth > MaxASTDepth {
		return nil, fmt.Errorf("%w: exceeds max nesting depth %d", ErrInvalidMatch, MaxASTDepth)
	}
	if v.Kind != ir.KindObject {
		return nil, fmt.Errorf("%w: match node must be an object", ErrInvalidMatch)
	}

	allVal, hasAll := v.Get("all")
	anyVal, hasAny := v.Get("any")
	notVal, hasNot := v.Get("not")
	pathVal, hasPath := v.Get("path")

	branches := 0
	if hasAll {
		branches++
	}
	if hasAny {
		branches++
	}
	if hasNot {
		branches++
	}
	if hasPath {
		branches++
	}
	if branches != 1 {
		return nil, fmt.Errorf("%w: expected exactly one of 'all', 'any', 'not', or 'path'", ErrInvalidMatch)
	}

	if hasAll {
		if allVal.Kind != ir.KindArray || len(allVal.Arr) == 0 {
			return nil, fmt.Errorf("%w: 'all' must be a non-empty array", ErrInvalidMatch)
		}
		children := make([]*CompiledExpr, 0, len(allVal.Arr))
		for _, item := range allVal.Arr {
			c, err := compileNode(item, depth+1, count)
			if err != nil {
				return nil, err
			}
			children = append(children, c)
		}
		return &CompiledExpr{all: children}, nil
	}

	if hasAny {
		if anyVal.Kind != ir.KindArray || len(anyVal.Arr) == 0 {
			return nil, fmt.Errorf("%w: 'any' must be a non-empty array", ErrInvalidMatch)
		}
		children := make([]*CompiledExpr, 0, len(anyVal.Arr))
		for _, item := range anyVal.Arr {
			c, err := compileNode(item, depth+1, count)
			if err != nil {
				return nil, err
			}
			children = append(children, c)
		}
		return &CompiledExpr{any: children}, nil
	}

	if hasNot {
		c, err := compileNode(notVal, depth+1, count)
		if err != nil {
			return nil, err
		}
		return &CompiledExpr{not: c}, nil
	}

	// Leaf predicate
	*count++
	if *count > MaxPredicates {
		return nil, fmt.Errorf("%w: exceeds %d predicates", ErrInvalidMatch, MaxPredicates)
	}
	if pathVal.Kind != ir.KindString {
		return nil, fmt.Errorf("%w: 'path' must be a string", ErrInvalidMatch)
	}
	cp, err := jsonpath.Compile(pathVal.Str)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMatch, err)
	}
	opVal, hasOp := v.Get("op")
	if !hasOp || opVal.Kind != ir.KindString {
		return nil, fmt.Errorf("%w: leaf predicate requires string 'op'", ErrInvalidMatch)
	}
	op := strings.ToLower(strings.TrimSpace(opVal.Str))
	node := &CompiledExpr{path: cp, op: op}

	switch op {
	case "exists", "not_exists", "is_null", "not_null":
		return node, nil
	case "eq", "neq":
		rhs, ok := v.Get("value")
		if !ok {
			return nil, fmt.Errorf("%w: op %q requires 'value'", ErrInvalidMatch, op)
		}
		node.val = rhs
		return node, nil
	case "gt", "gte", "lt", "lte":
		rhs, ok := v.Get("value")
		if !ok {
			return nil, fmt.Errorf("%w: op %q requires numeric 'value'", ErrInvalidMatch, op)
		}
		r, err := decimal.Parse(rhs.ToScalarAny())
		if err != nil {
			return nil, fmt.Errorf("%w: op %q requires valid decimal 'value': %v", ErrInvalidMatch, op, err)
		}
		node.val = rhs
		node.valRat = r
		return node, nil
	case "between":
		minV, okMin := v.Get("min")
		maxV, okMax := v.Get("max")
		if !okMin || !okMax {
			return nil, fmt.Errorf("%w: op 'between' requires 'min' and 'max'", ErrInvalidMatch)
		}
		minRat, err1 := decimal.Parse(minV.ToScalarAny())
		maxRat, err2 := decimal.Parse(maxV.ToScalarAny())
		if err1 != nil || err2 != nil || minRat.Cmp(maxRat) > 0 {
			return nil, fmt.Errorf("%w: op 'between' requires valid decimal min <= max", ErrInvalidMatch)
		}
		node.minVal = minV
		node.maxVal = maxV
		node.minRat = minRat
		node.maxRat = maxRat
		return node, nil
	case "in", "nin":
		vals, ok := v.Get("values")
		if !ok || vals.Kind != ir.KindArray || len(vals.Arr) == 0 || len(vals.Arr) > MaxSetValues {
			return nil, fmt.Errorf("%w: op %q requires 'values' array (1..%d items)", ErrInvalidMatch, op, MaxSetValues)
		}
		node.vals = vals.Arr
		return node, nil
	case "prefix", "suffix", "contains":
		rhs, ok := v.Get("value")
		if !ok || rhs.Kind != ir.KindString {
			return nil, fmt.Errorf("%w: op %q requires string 'value'", ErrInvalidMatch, op)
		}
		node.val = rhs
		return node, nil
	case "regex":
		pat, ok := v.Get("pattern")
		if !ok {
			pat, ok = v.Get("value")
		}
		if !ok || pat.Kind != ir.KindString || pat.Str == "" || len(pat.Str) > MaxRegexLen {
			return nil, fmt.Errorf("%w: op 'regex' requires pattern string (1..%d chars)", ErrInvalidMatch, MaxRegexLen)
		}
		re, err := regexp.Compile(pat.Str)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid regex %q: %v", ErrInvalidMatch, pat.Str, err)
		}
		node.re = re
		return node, nil
	default:
		return nil, fmt.Errorf("%w: unsupported op %q", ErrInvalidMatch, op)
	}
}

func (e *CompiledExpr) Eval(sc jsonpath.Scope) bool {
	if e == nil || e.isAlwaysTrue {
		return true
	}
	if len(e.all) > 0 {
		for _, c := range e.all {
			if !c.Eval(sc) {
				return false
			}
		}
		return true
	}
	if len(e.any) > 0 {
		for _, c := range e.any {
			if c.Eval(sc) {
				return true
			}
		}
		return false
	}
	if e.not != nil {
		return !e.not.Eval(sc)
	}

	if e.path.HasWildcard() {
		items := e.path.EvalAll(sc)
		if e.op == "exists" {
			return len(items) > 0
		}
		if e.op == "not_exists" {
			return len(items) == 0
		}
		if e.op == "neq" || e.op == "nin" {
			for _, it := range items {
				if !e.evalScalar(it, true) {
					return false
				}
			}
			return len(items) > 0
		}
		for _, it := range items {
			if e.evalScalar(it, true) {
				return true
			}
		}
		return false
	}

	actual, exists := e.path.EvalSingle(sc)
	return e.evalScalar(actual, exists)
}

func (e *CompiledExpr) evalScalar(actual ir.Value, exists bool) bool {
	switch e.op {
	case "exists":
		return exists
	case "not_exists":
		return !exists
	case "is_null":
		return exists && actual.Kind == ir.KindNull
	case "not_null":
		return exists && actual.Kind != ir.KindNull
	}
	if !exists {
		return e.op == "neq" || e.op == "nin"
	}
	switch e.op {
	case "eq":
		return ir.Equal(actual, e.val)
	case "neq":
		return !ir.Equal(actual, e.val)
	case "gt", "gte", "lt", "lte":
		aRat, err1 := decimal.Parse(actual.ToScalarAny())
		if err1 != nil {
			return false
		}
		bRat := e.valRat
		if bRat == nil {
			var err2 error
			bRat, err2 = decimal.Parse(e.val.ToScalarAny())
			if err2 != nil {
				return false
			}
		}
		cmp := aRat.Cmp(bRat)
		switch e.op {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		case "lte":
			return cmp <= 0
		}
	case "between":
		aRat, errA := decimal.Parse(actual.ToScalarAny())
		if errA != nil {
			return false
		}
		minR := e.minRat
		if minR == nil {
			var errMin error
			minR, errMin = decimal.Parse(e.minVal.ToScalarAny())
			if errMin != nil {
				return false
			}
		}
		maxR := e.maxRat
		if maxR == nil {
			var errMax error
			maxR, errMax = decimal.Parse(e.maxVal.ToScalarAny())
			if errMax != nil {
				return false
			}
		}
		return aRat.Cmp(minR) >= 0 && aRat.Cmp(maxR) <= 0
	case "in":
		for _, cand := range e.vals {
			if ir.Equal(actual, cand) {
				return true
			}
		}
		return false
	case "nin":
		for _, cand := range e.vals {
			if ir.Equal(actual, cand) {
				return false
			}
		}
		return true
	case "prefix":
		return actual.Kind == ir.KindString && strings.HasPrefix(actual.Str, e.val.Str)
	case "suffix":
		return actual.Kind == ir.KindString && strings.HasSuffix(actual.Str, e.val.Str)
	case "contains":
		if actual.Kind == ir.KindString {
			return strings.Contains(actual.Str, e.val.Str)
		}
		if actual.Kind == ir.KindArray {
			for _, elem := range actual.Arr {
				if ir.Equal(elem, e.val) {
					return true
				}
			}
		}
		return false
	case "regex":
		return actual.Kind == ir.KindString && e.re.MatchString(actual.Str)
	}
	return false
}
