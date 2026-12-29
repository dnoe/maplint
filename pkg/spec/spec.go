package spec

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dnoe/maplint/pkg/decimal"
	"github.com/dnoe/maplint/pkg/ir"
)

var ErrInvalidSpec = errors.New("invalid spec syntax")

// NormalizeToJSON converts strict JSON, JSONC (// and # comments + trailing commas),
// or a clean indentation-based YAML document into canonical ordered JSON bytes without float64.
func NormalizeToJSON(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty spec", ErrInvalidSpec)
	}
	// Strip UTF-8 BOM if present.
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty spec", ErrInvalidSpec)
	}

	// Fast path: strict JSON.
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if val, err := ir.DecodeJSON(trimmed); err == nil {
			return ir.EncodeJSON(val, false)
		}
	}

	// Try JSONC (strip comments & trailing commas) only when input starts with '{' or '[' after comments.
	if looksLikeJSONC(trimmed) {
		stripped, err := stripJSONCCommentsAndTrailingCommas(trimmed)
		if err != nil {
			return nil, err
		}
		strippedTrimmed := bytes.TrimSpace(stripped)
		if len(strippedTrimmed) > 0 && (strippedTrimmed[0] == '{' || strippedTrimmed[0] == '[') {
			val, err := ir.DecodeJSON(strippedTrimmed)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrInvalidSpec, err)
			}
			return ir.EncodeJSON(val, false)
		}
	}

	// Otherwise parse zero-float YAML subset into ir.Value and serialize to canonical JSON.
	val, err := parseYAMLSubset(string(trimmed))
	if err != nil {
		return nil, err
	}
	return ir.EncodeJSON(val, false)
}

func looksLikeJSONC(src []byte) bool {
	i := 0
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '#' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				closed := false
				for i+1 < len(src) {
					if src[i] == '*' && src[i+1] == '/' {
						i += 2
						closed = true
						break
					}
					i++
				}
				if !closed {
					// Pass to stripJSONCCommentsAndTrailingCommas so leading unterminated /* triggers ErrInvalidSpec.
					return true
				}
				continue
			}
		}
		return c == '{' || c == '['
	}
	return false
}

func stripJSONCCommentsAndTrailingCommas(src []byte) ([]byte, error) {
	var out bytes.Buffer
	inStr := false
	esc := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			out.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out.WriteByte(c)
			continue
		}
		if c == '#' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				out.WriteByte('\n')
			}
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) {
					out.WriteByte('\n')
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				closed := false
				for i+1 < len(src) {
					if src[i] == '*' && src[i+1] == '/' {
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					return nil, fmt.Errorf("%w: unterminated block comment", ErrInvalidSpec)
				}
				continue
			}
		}
		out.WriteByte(c)
	}

	// Second pass: drop trailing commas immediately preceding '}' or ']'.
	intermediate := out.Bytes()
	var clean bytes.Buffer
	inStr = false
	esc = false
	for i := 0; i < len(intermediate); i++ {
		c := intermediate[i]
		if inStr {
			clean.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			clean.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(intermediate) && (intermediate[j] == ' ' || intermediate[j] == '\t' || intermediate[j] == '\r' || intermediate[j] == '\n') {
				j++
			}
			if j < len(intermediate) && (intermediate[j] == '}' || intermediate[j] == ']') {
				continue
			}
		}
		clean.WriteByte(c)
	}
	return clean.Bytes(), nil
}

type yamlLine struct {
	lineNo int
	indent int
	text   string
}

func parseYAMLSubset(src string) (ir.Value, error) {
	rawLines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for idx, raw := range rawLines {
		cleaned := stripYAMLInlineComment(raw)
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" || trimmed == "---" || trimmed == "..." {
			continue
		}
		indent := 0
		for i := 0; i < len(cleaned); i++ {
			if cleaned[i] == ' ' {
				indent++
			} else if cleaned[i] == '\t' {
				return ir.Value{}, fmt.Errorf("%w: tab indentation not allowed in YAML at line %d", ErrInvalidSpec, idx+1)
			} else {
				break
			}
		}
		lines = append(lines, yamlLine{
			lineNo: idx + 1,
			indent: indent,
			text:   trimmed,
		})
	}
	if len(lines) == 0 {
		return ir.Value{}, fmt.Errorf("%w: empty YAML document", ErrInvalidSpec)
	}
	val, next, err := parseYAMLBlock(lines, 0, lines[0].indent, 0)
	if err != nil {
		return ir.Value{}, err
	}
	if next != len(lines) {
		return ir.Value{}, fmt.Errorf("%w: unexpected YAML content at line %d", ErrInvalidSpec, lines[next].lineNo)
	}
	return val, nil
}

func canOpenYAMLQuote(line string, idx int) bool {
	if idx == 0 {
		return true
	}
	prev := line[idx-1]
	return prev == ' ' || prev == '\t' || prev == ':' || prev == '-' || prev == '[' || prev == ',' ||
		prev == '{' || prev == '(' || prev == '=' || prev == '!'
}

func stripYAMLInlineComment(line string) string {
	inSingle := false
	inDouble := false
	esc := false
	for i := 0; i < len(line); i++ {
		c := line[i]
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
		if inSingle {
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if c == '"' && canOpenYAMLQuote(line, i) {
			inDouble = true
			continue
		}
		if c == '\'' && canOpenYAMLQuote(line, i) {
			inSingle = true
			continue
		}
		if c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return strings.TrimRight(line, " \t")
}

func parseYAMLBlock(lines []yamlLine, pos int, baseIndent int, depth int) (ir.Value, int, error) {
	if depth > ir.MaxDepth {
		return ir.Value{}, pos, ir.ErrMaxDepth
	}
	if pos >= len(lines) {
		return ir.Null(), pos, nil
	}
	if strings.HasPrefix(lines[pos].text, "- ") || lines[pos].text == "-" {
		return parseYAMLSeq(lines, pos, baseIndent, depth)
	}
	return parseYAMLMap(lines, pos, baseIndent, depth)
}

func parseYAMLSeq(lines []yamlLine, pos int, baseIndent int, depth int) (ir.Value, int, error) {
	items := make([]ir.Value, 0)
	for pos < len(lines) && lines[pos].indent == baseIndent {
		txt := lines[pos].text
		if txt != "-" && !strings.HasPrefix(txt, "- ") {
			break
		}
		lineNo := lines[pos].lineNo
		rest := ""
		if len(txt) > 2 {
			rest = strings.TrimSpace(txt[2:])
		}
		pos++
		if rest == "" {
			if pos >= len(lines) || lines[pos].indent <= baseIndent {
				items = append(items, ir.Null())
				continue
			}
			elem, nextPos, err := parseYAMLBlock(lines, pos, lines[pos].indent, depth+1)
			if err != nil {
				return ir.Value{}, pos, err
			}
			items = append(items, elem)
			pos = nextPos
			continue
		}
		// Inline JSON/YAML flow object/array or inline map item `- key: val`
		if strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") {
			elem, err := parseYAMLFlowOrJSON(rest, lineNo, depth+1)
			if err != nil {
				return ir.Value{}, pos, err
			}
			items = append(items, elem)
			continue
		}
		if k, vPart, hasKV := splitYAMLKeyVal(rest); hasKV {
			afterDash := txt[1:]
			leadingSpaces := len(afterDash) - len(strings.TrimLeft(afterDash, " "))
			itemIndent := baseIndent + 1 + leadingSpaces
			fields := make([]ir.Field, 0, 4)
			var firstVal ir.Value
			var err error
			if vPart == "" {
				if pos < len(lines) && (lines[pos].indent > itemIndent || (lines[pos].indent == itemIndent && (lines[pos].text == "-" || strings.HasPrefix(lines[pos].text, "- ")))) {
					firstVal, pos, err = parseYAMLBlock(lines, pos, lines[pos].indent, depth+1)
					if err != nil {
						return ir.Value{}, pos, err
					}
				} else {
					firstVal = ir.Null()
				}
			} else {
				firstVal, err = parseYAMLScalarOrInline(vPart, lineNo)
				if err != nil {
					return ir.Value{}, pos, err
				}
			}
			fields = append(fields, ir.Field{Key: k, Val: firstVal})
			if pos < len(lines) && lines[pos].indent == itemIndent && lines[pos].text != "-" && !strings.HasPrefix(lines[pos].text, "- ") {
				moreObj, nextPos, err := parseYAMLMap(lines, pos, itemIndent, depth+1)
				if err != nil {
					return ir.Value{}, pos, err
				}
				for _, mf := range moreObj.Fields {
					if mf.Key == k {
						return ir.Value{}, pos, fmt.Errorf("%w: duplicate key %q in YAML sequence item", ErrInvalidSpec, k)
					}
				}
				fields = append(fields, moreObj.Fields...)
				pos = nextPos
			}
			items = append(items, ir.Object(fields))
			continue
		}
		val, err := parseYAMLScalarOrInline(rest, lineNo)
		if err != nil {
			return ir.Value{}, pos, err
		}
		items = append(items, val)
	}
	return ir.Array(items), pos, nil
}

func parseYAMLMap(lines []yamlLine, pos int, baseIndent int, depth int) (ir.Value, int, error) {
	fields := make([]ir.Field, 0)
	index := make(map[string]int)
	for pos < len(lines) && lines[pos].indent == baseIndent {
		txt := lines[pos].text
		if txt == "-" || strings.HasPrefix(txt, "- ") {
			break
		}
		lineNo := lines[pos].lineNo
		key, vPart, ok := splitYAMLKeyVal(txt)
		if !ok {
			return ir.Value{}, pos, fmt.Errorf("%w: expected key: value at line %d", ErrInvalidSpec, lineNo)
		}
		pos++
		var val ir.Value
		var err error
		if vPart == "" {
			if pos < len(lines) && (lines[pos].indent > baseIndent || (lines[pos].indent == baseIndent && (lines[pos].text == "-" || strings.HasPrefix(lines[pos].text, "- ")))) {
				val, pos, err = parseYAMLBlock(lines, pos, lines[pos].indent, depth+1)
				if err != nil {
					return ir.Value{}, pos, err
				}
			} else {
				val = ir.Null()
			}
		} else {
			val, err = parseYAMLScalarOrInline(vPart, lineNo)
			if err != nil {
				return ir.Value{}, pos, err
			}
		}
		if _, dup := index[key]; dup {
			return ir.Value{}, pos, fmt.Errorf("%w: duplicate key %q in YAML map at line %d", ErrInvalidSpec, key, lineNo)
		}
		index[key] = len(fields)
		fields = append(fields, ir.Field{Key: key, Val: val})
	}
	return ir.Object(fields), pos, nil
}

func splitYAMLKeyVal(s string) (string, string, bool) {
	inSingle := false
	inDouble := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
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
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		if c == ':' && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
			rawKey := strings.TrimSpace(s[:i])
			key, err := unquoteYAMLKey(rawKey)
			if err != nil || key == "" {
				return "", "", false
			}
			val := strings.TrimSpace(s[i+1:])
			return key, val, true
		}
	}
	return "", "", false
}

func unquoteYAMLKey(k string) (string, error) {
	if len(k) >= 2 && k[0] == '"' && k[len(k)-1] == '"' {
		return strconv.Unquote(k)
	}
	if len(k) >= 2 && k[0] == '\'' && k[len(k)-1] == '\'' {
		return strings.ReplaceAll(k[1:len(k)-1], "''", "'"), nil
	}
	return k, nil
}

func parseYAMLScalarOrInline(raw string, lineNo int) (ir.Value, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		return parseYAMLFlowOrJSON(s, lineNo, 0)
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		uq, err := strconv.Unquote(s)
		if err != nil {
			return ir.Value{}, fmt.Errorf("%w: invalid double-quoted string at line %d: %v", ErrInvalidSpec, lineNo, err)
		}
		return ir.String(uq), nil
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return ir.String(strings.ReplaceAll(s[1:len(s)-1], "''", "'")), nil
	}
	switch s {
	case "null", "~":
		return ir.Null(), nil
	case "true":
		return ir.Bool(true), nil
	case "false":
		return ir.Bool(false), nil
	}
	// Preserve non-RFC-8259 scalars like 0850, 007, 12., +12, or .5 as strings;
	// strict RFC 8259 JSON decimal numbers become exact KindNumber.
	if isJSONNumberLiteral(s) {
		return ir.Number(s)
	}
	return ir.String(s), nil
}

func isJSONNumberLiteral(s string) bool {
	return decimal.ValidateJSONNumber(s) == nil
}

func hasSingleQuoteOutsideDoubleQuotes(s string) bool {
	inDouble := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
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
		if c == '"' {
			inDouble = true
		} else if c == '\'' {
			return true
		}
	}
	return false
}

func parseYAMLFlowOrJSON(raw string, lineNo int, depth int) (ir.Value, error) {
	if depth > ir.MaxDepth {
		return ir.Value{}, ir.ErrMaxDepth
	}
	if !hasSingleQuoteOutsideDoubleQuotes(raw) {
		stripped, sErr := stripJSONCCommentsAndTrailingCommas([]byte(raw))
		if sErr != nil {
			return ir.Value{}, sErr
		}
		if val, err := ir.DecodeJSON(stripped); err == nil {
			return val, nil
		} else if errors.Is(err, ir.ErrInvalidJSON) && strings.Contains(err.Error(), "duplicate object key") {
			if idx := strings.Index(err.Error(), `"`); idx >= 0 {
				if k, uerr := strconv.Unquote(err.Error()[idx:]); uerr == nil {
					return ir.Value{}, fmt.Errorf("%w: duplicate key %q in YAML flow map at line %d", ErrInvalidSpec, k, lineNo)
				}
			}
			return ir.Value{}, fmt.Errorf("%w: %v at line %d", ErrInvalidSpec, err, lineNo)
		}
	}
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return ir.Array([]ir.Value{}), nil
		}
		parts, err := splitYAMLFlowItems(inner, lineNo)
		if err != nil {
			return ir.Value{}, err
		}
		out := make([]ir.Value, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			var elem ir.Value
			if strings.HasPrefix(p, "[") || strings.HasPrefix(p, "{") {
				elem, err = parseYAMLFlowOrJSON(p, lineNo, depth+1)
			} else {
				elem, err = parseYAMLScalarOrInline(p, lineNo)
			}
			if err != nil {
				return ir.Value{}, err
			}
			out = append(out, elem)
		}
		return ir.Array(out), nil
	}
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return ir.Object([]ir.Field{}), nil
		}
		parts, err := splitYAMLFlowItems(inner, lineNo)
		if err != nil {
			return ir.Value{}, err
		}
		fields := make([]ir.Field, 0, len(parts))
		seen := make(map[string]int, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			k, vPart, ok := splitYAMLKeyVal(p)
			if !ok {
				return ir.Value{}, fmt.Errorf("%w: invalid YAML flow map entry %q at line %d", ErrInvalidSpec, p, lineNo)
			}
			var val ir.Value
			if strings.HasPrefix(vPart, "[") || strings.HasPrefix(vPart, "{") {
				val, err = parseYAMLFlowOrJSON(vPart, lineNo, depth+1)
			} else {
				val, err = parseYAMLScalarOrInline(vPart, lineNo)
			}
			if err != nil {
				return ir.Value{}, err
			}
			if _, dup := seen[k]; dup {
				return ir.Value{}, fmt.Errorf("%w: duplicate key %q in YAML flow map at line %d", ErrInvalidSpec, k, lineNo)
			}
			seen[k] = len(fields)
			fields = append(fields, ir.Field{Key: k, Val: val})
		}
		return ir.Object(fields), nil
	}
	return ir.Value{}, fmt.Errorf("%w: invalid YAML flow collection at line %d", ErrInvalidSpec, lineNo)
}

func splitYAMLFlowItems(s string, lineNo int) ([]string, error) {
	var parts []string
	start := 0
	depth := 0
	inSingle := false
	inDouble := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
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
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[', '{':
			depth++
		case ']', '}':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("%w: unmatched closing bracket in YAML flow collection at line %d", ErrInvalidSpec, lineNo)
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	if inSingle || inDouble || depth != 0 {
		return nil, fmt.Errorf("%w: unclosed YAML flow collection at line %d", ErrInvalidSpec, lineNo)
	}
	parts = append(parts, s[start:])
	return parts, nil
}
