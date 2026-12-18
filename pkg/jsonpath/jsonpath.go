package jsonpath

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dnoe/maplint/pkg/ir"
)

const (
	MaxExprLen         = 512
	MaxSegments        = 16
	MaxWildcardMatches = 50000
)

var (
	ErrInvalidPath = errors.New("invalid jsonpath expression")
	ErrNotFound    = errors.New("jsonpath value not found")
)

type StepKind uint8

const (
	StepField StepKind = iota
	StepIndex
	StepWildcard
)

type Step struct {
	Kind  StepKind
	Field string
	Index int
}

// CompiledPath represents a parsed JSONPath rooted at "$" (current context) or "$<var>" (e.g. "$root", "$item", "$headers", "$index").
type CompiledPath struct {
	Raw      string
	RootName string // "" for "$", or "root", "item", "headers", etc.
	Steps    []Step
}

// Scope supplies bound root variables during evaluation.
type Scope struct {
	Current ir.Value            // "$"
	Root    ir.Value            // "$root"
	Headers ir.Value            // "$headers" (KindObject with lowercase keys)
	Vars    map[string]ir.Value // e.g., "item", "item_index", "split_index"
}

func Compile(expr string) (CompiledPath, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" || len(trimmed) > MaxExprLen {
		return CompiledPath{}, fmt.Errorf("%w: empty or exceeds %d chars", ErrInvalidPath, MaxExprLen)
	}
	if trimmed[0] != '$' {
		return CompiledPath{}, fmt.Errorf("%w: must start with '$': %q", ErrInvalidPath, trimmed)
	}
	rest := trimmed[1:]
	rootName := ""
	if len(rest) > 0 && rest[0] != '.' && rest[0] != '[' {
		end := 0
		for end < len(rest) && isIdentChar(rest[end], end == 0) {
			end++
		}
		if end == 0 {
			return CompiledPath{}, fmt.Errorf("%w: unexpected character after '$' in %q", ErrInvalidPath, trimmed)
		}
		rootName = rest[:end]
		rest = rest[end:]
	}
	steps, err := parseSteps(rest)
	if err != nil {
		return CompiledPath{}, fmt.Errorf("%w: %v in %q", ErrInvalidPath, err, trimmed)
	}
	return CompiledPath{
		Raw:      trimmed,
		RootName: rootName,
		Steps:    steps,
	}, nil
}

func (p CompiledPath) HasWildcard() bool {
	for _, st := range p.Steps {
		if st.Kind == StepWildcard {
			return true
		}
	}
	return false
}

// EvalSingle resolves a single ir.Value. If the path contains a wildcard [*], it returns a KindArray of all matched items.
func (p CompiledPath) EvalSingle(sc Scope) (ir.Value, bool) {
	base, ok := resolveRoot(p.RootName, sc)
	if !ok {
		return ir.Value{}, false
	}
	if len(p.Steps) == 0 {
		return base, true
	}
	if !p.HasWildcard() {
		cur := base
		for i, st := range p.Steps {
			switch st.Kind {
			case StepField:
				var found bool
				if p.RootName == "headers" && i == 0 {
					cur, found = cur.GetCaseInsensitive(st.Field)
				} else {
					cur, found = cur.Get(st.Field)
				}
				if !found {
					return ir.Value{}, false
				}
			case StepIndex:
				if cur.Kind != ir.KindArray || st.Index < 0 || st.Index >= len(cur.Arr) {
					return ir.Value{}, false
				}
				cur = cur.Arr[st.Index]
			}
		}
		return cur, true
	}
	matches := p.EvalAll(sc)
	return ir.Array(matches), len(matches) > 0
}

// EvalAll returns all values matched by p (expanding [*] wildcards in order), capped at MaxWildcardMatches.
func (p CompiledPath) EvalAll(sc Scope) []ir.Value {
	out, _ := p.EvalAllBounded(sc, MaxWildcardMatches)
	return out
}

// EvalAllBounded returns all values matched by p, stopping once limit+1 matches are reached.
// The boolean result is true when matches exceeded limit.
func (p CompiledPath) EvalAllBounded(sc Scope, limit int) ([]ir.Value, bool) {
	base, ok := resolveRoot(p.RootName, sc)
	if !ok {
		return nil, false
	}
	out := make([]ir.Value, 0, 4)
	exceeded := evalWildcardStepsBounded(base, p.Steps, p.RootName == "headers", 0, false, limit, &out)
	return out, exceeded
}

// EvalSequence evaluates a collection expression for `split`, `$map`, or `rows_from`:
// - If p contains `[*]`, returns all expanded wildcard matches (unfolding a single non-null object/scalar at `[*]` for XML 1-item batch compatibility).
// - Otherwise if p resolves to a KindArray, returns its slice elements.
// - Otherwise if p resolves to a non-null single value, wraps it as a 1-element slice.
func (p CompiledPath) EvalSequence(sc Scope) []ir.Value {
	out, _ := p.EvalSequenceBounded(sc, 0)
	return out
}

// EvalSequenceBounded evaluates a collection expression like EvalSequence, stopping early when wildcard expansion exceeds limit (if limit > 0).
func (p CompiledPath) EvalSequenceBounded(sc Scope, limit int) ([]ir.Value, bool) {
	if p.HasWildcard() {
		base, ok := resolveRoot(p.RootName, sc)
		if !ok {
			return nil, false
		}
		out := make([]ir.Value, 0, 4)
		exceeded := evalWildcardStepsBounded(base, p.Steps, p.RootName == "headers", 0, true, limit, &out)
		return out, exceeded
	}
	val, ok := p.EvalSingle(sc)
	if !ok || val.Kind == ir.KindNull {
		return nil, false
	}
	if val.Kind == ir.KindArray {
		if limit > 0 && len(val.Arr) > limit {
			return val.Arr[:limit+1], true
		}
		return val.Arr, false
	}
	return []ir.Value{val}, false
}

func resolveRoot(name string, sc Scope) (ir.Value, bool) {
	switch name {
	case "":
		return sc.Current, true
	case "root":
		if sc.Root.Kind == ir.KindNull && len(sc.Root.Fields) == 0 && sc.Current.Kind != ir.KindNull {
			return sc.Current, true
		}
		return sc.Root, true
	case "headers":
		return sc.Headers, true
	default:
		if sc.Vars != nil {
			v, ok := sc.Vars[name]
			return v, ok
		}
		return ir.Value{}, false
	}
}

func evalWildcardStepsBounded(cur ir.Value, steps []Step, ciFirst bool, stepIdx int, unfoldSingle bool, limit int, out *[]ir.Value) bool {
	if limit > 0 && len(*out) > limit {
		return true
	}
	if stepIdx >= len(steps) {
		*out = append(*out, cur)
		return limit > 0 && len(*out) > limit
	}
	st := steps[stepIdx]
	switch st.Kind {
	case StepField:
		var next ir.Value
		var ok bool
		if ciFirst && stepIdx == 0 {
			next, ok = cur.GetCaseInsensitive(st.Field)
		} else {
			next, ok = cur.Get(st.Field)
		}
		if ok {
			return evalWildcardStepsBounded(next, steps, ciFirst, stepIdx+1, unfoldSingle, limit, out)
		}
	case StepIndex:
		if cur.Kind == ir.KindArray && st.Index >= 0 && st.Index < len(cur.Arr) {
			return evalWildcardStepsBounded(cur.Arr[st.Index], steps, ciFirst, stepIdx+1, unfoldSingle, limit, out)
		}
	case StepWildcard:
		if cur.Kind == ir.KindArray {
			for _, elem := range cur.Arr {
				if evalWildcardStepsBounded(elem, steps, ciFirst, stepIdx+1, unfoldSingle, limit, out) {
					return true
				}
			}
		} else if unfoldSingle && cur.Kind != ir.KindNull {
			return evalWildcardStepsBounded(cur, steps, ciFirst, stepIdx+1, unfoldSingle, limit, out)
		}
	}
	return false
}

func parseSteps(s string) ([]Step, error) {
	if s == "" {
		return nil, nil
	}
	steps := make([]Step, 0, 4)
	i := 0
	for i < len(s) {
		if len(steps) >= MaxSegments {
			return nil, fmt.Errorf("exceeds %d segments", MaxSegments)
		}
		switch s[i] {
		case '.':
			i++
			if i >= len(s) {
				return nil, errors.New("trailing dot")
			}
			start := i
			for i < len(s) && s[i] != '.' && s[i] != '[' {
				if !isFieldChar(s[i]) {
					return nil, fmt.Errorf("invalid field character %q", s[i])
				}
				i++
			}
			if i == start {
				return nil, errors.New("empty field segment")
			}
			steps = append(steps, Step{Kind: StepField, Field: s[start:i]})
		case '[':
			i++
			if i >= len(s) {
				return nil, errors.New("unclosed '['")
			}
			if s[i] == '*' {
				i++
				if i >= len(s) || s[i] != ']' {
					return nil, errors.New("expected ']' after '*'")
				}
				i++
				steps = append(steps, Step{Kind: StepWildcard})
			} else if s[i] == '\'' || s[i] == '"' {
				quote := s[i]
				i++
				var b strings.Builder
				closed := false
				for i < len(s) {
					ch := s[i]
					i++
					if ch == '\\' && i < len(s) {
						b.WriteByte(s[i])
						i++
						continue
					}
					if ch == quote {
						closed = true
						break
					}
					b.WriteByte(ch)
				}
				if !closed || i >= len(s) || s[i] != ']' {
					return nil, errors.New("malformed bracketed field name")
				}
				i++
				if b.Len() == 0 {
					return nil, errors.New("empty bracketed field name")
				}
				steps = append(steps, Step{Kind: StepField, Field: b.String()})
			} else {
				start := i
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
				if i == start || i >= len(s) || s[i] != ']' {
					return nil, errors.New("expected non-negative integer or '*' inside '[...]'")
				}
				idx, err := strconv.Atoi(s[start:i])
				if err != nil || idx < 0 {
					return nil, errors.New("invalid array index")
				}
				i++
				steps = append(steps, Step{Kind: StepIndex, Index: idx})
			}
		default:
			return nil, fmt.Errorf("expected '.' or '[' at %q", s[i:])
		}
	}
	return steps, nil
}

func isIdentChar(c byte, first bool) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
		return true
	}
	return !first && c >= '0' && c <= '9'
}

// ValidateVarName validates a user-defined binding variable name ($as, row_var, split_var)
// against ^[a-zA-Z_][a-zA-Z0-9_]*$ and rejects reserved names ("root", "headers").
func ValidateVarName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: variable name must be non-empty", ErrInvalidPath)
	}
	if name == "root" || name == "headers" {
		return fmt.Errorf("%w: variable name %q is reserved", ErrInvalidPath, name)
	}
	for i := 0; i < len(name); i++ {
		if !isIdentChar(name[i], i == 0) {
			return fmt.Errorf("%w: invalid variable name %q (must match ^[a-zA-Z_][a-zA-Z0-9_]*$)", ErrInvalidPath, name)
		}
	}
	return nil
}

func isFieldChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_' || c == '-' || c == '@' || c == '#'
}
