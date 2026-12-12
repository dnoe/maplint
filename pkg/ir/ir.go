package ir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dnoe/maplint/pkg/decimal"
)

const (
	MaxDepth             = 32
	MaxScalarStringBytes = 256 << 10
)

var (
	ErrInvalidJSON    = errors.New("invalid JSON document")
	ErrMaxDepth       = errors.New("JSON nesting exceeds maximum depth")
	ErrOutputTooLarge = errors.New("output exceeds size limit")
)

type Kind uint8

const (
	KindNull Kind = iota
	KindBool
	KindNumber
	KindString
	KindArray
	KindObject
)

func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindBool:
		return "bool"
	case KindNumber:
		return "number"
	case KindString:
		return "string"
	case KindArray:
		return "array"
	case KindObject:
		return "object"
	default:
		return "unknown"
	}
}

type Field struct {
	Key string
	Val Value
}

// Value is an immutable-by-convention, exact-typed, key-order-preserving JSON/IR node.
type Value struct {
	Kind   Kind
	Bool   bool
	Num    json.Number
	Str    string
	Arr    []Value
	Fields []Field
}

func Null() Value                 { return Value{Kind: KindNull} }
func Bool(b bool) Value           { return Value{Kind: KindBool, Bool: b} }
func String(s string) Value       { return Value{Kind: KindString, Str: s} }
func Array(items []Value) Value   { return Value{Kind: KindArray, Arr: items} }
func Object(fields []Field) Value { return Value{Kind: KindObject, Fields: fields} }

func Number(raw string) (Value, error) {
	trimmed := strings.TrimSpace(raw)
	if err := decimal.ValidateJSONNumber(trimmed); err != nil {
		return Value{}, err
	}
	return Value{Kind: KindNumber, Num: json.Number(trimmed)}, nil
}

func MustInt64(n int64) Value {
	return Value{Kind: KindNumber, Num: json.Number(strconv.FormatInt(n, 10))}
}

func (v Value) IsNull() bool { return v.Kind == KindNull }

// Get looks up a field by exact key on KindObject (last key wins if duplicated in raw JSON, matching standard behavior).
func (v Value) Get(key string) (Value, bool) {
	if v.Kind != KindObject {
		return Value{}, false
	}
	for i := len(v.Fields) - 1; i >= 0; i-- {
		if v.Fields[i].Key == key {
			return v.Fields[i].Val, true
		}
	}
	return Value{}, false
}

// GetCaseInsensitive looks up a field ignoring ASCII case (useful for HTTP headers).
func (v Value) GetCaseInsensitive(key string) (Value, bool) {
	if v.Kind != KindObject {
		return Value{}, false
	}
	for i := len(v.Fields) - 1; i >= 0; i-- {
		if strings.EqualFold(v.Fields[i].Key, key) {
			return v.Fields[i].Val, true
		}
	}
	return Value{}, false
}

// ScalarString converts scalar values to their canonical string representation for interpolation / CSV / XML / headers.
func (v Value) ScalarString() (string, error) {
	switch v.Kind {
	case KindNull:
		return "", nil
	case KindBool:
		if v.Bool {
			return "true", nil
		}
		return "false", nil
	case KindNumber:
		return v.Num.String(), nil
	case KindString:
		if len(v.Str) > MaxScalarStringBytes {
			return "", fmt.Errorf("%w: string exceeds %d bytes", ErrOutputTooLarge, MaxScalarStringBytes)
		}
		return v.Str, nil
	default:
		b, err := EncodeJSONBounded(v, false, MaxScalarStringBytes)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

// ToScalarAny returns bool, string, json.Number, or nil for scalar comparisons; non-scalars return v itself.
func (v Value) ToScalarAny() any {
	switch v.Kind {
	case KindNull:
		return nil
	case KindBool:
		return v.Bool
	case KindNumber:
		return v.Num
	case KindString:
		return v.Str
	default:
		return v
	}
}

// Equal compares two Values deeply, using exact mathematical decimal equality for numbers.
func Equal(a, b Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case KindNull:
		return true
	case KindBool:
		return a.Bool == b.Bool
	case KindString:
		return a.Str == b.Str
	case KindNumber:
		return decimal.ValuesEqual(a.Num, b.Num)
	case KindArray:
		if len(a.Arr) != len(b.Arr) {
			return false
		}
		for i := range a.Arr {
			if !Equal(a.Arr[i], b.Arr[i]) {
				return false
			}
		}
		return true
	case KindObject:
		if len(a.Fields) == 0 && len(b.Fields) == 0 {
			return true
		}
		if len(a.Fields) == len(b.Fields) {
			sameOrder := true
			for i := range a.Fields {
				if a.Fields[i].Key != b.Fields[i].Key || !Equal(a.Fields[i].Val, b.Fields[i].Val) {
					sameOrder = false
					break
				}
			}
			if sameOrder {
				return true
			}
		}
		aMap := make(map[string]Value, len(a.Fields))
		for _, f := range a.Fields {
			aMap[f.Key] = f.Val
		}
		bMap := make(map[string]Value, len(b.Fields))
		for _, f := range b.Fields {
			bMap[f.Key] = f.Val
		}
		if len(aMap) != len(bMap) {
			return false
		}
		for k, av := range aMap {
			bv, ok := bMap[k]
			if !ok || !Equal(av, bv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// DecodeJSON parses a JSON document into an ordered, exact-decimal Value tree.
func DecodeJSON(raw []byte) (Value, error) {
	trimmed := bytes.TrimSpace(raw)
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return Value{}, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	val, err := decodeNode(dec, 0)
	if err != nil {
		return Value{}, err
	}
	if tok, err := dec.Token(); err != io.EOF {
		return Value{}, fmt.Errorf("%w: unexpected trailing token %v", ErrInvalidJSON, tok)
	}
	return val, nil
}

func decodeNode(dec *json.Decoder, depth int) (Value, error) {
	if depth > MaxDepth {
		return Value{}, ErrMaxDepth
	}
	tok, err := dec.Token()
	if err != nil {
		return Value{}, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
	}
	return decodeFromToken(dec, tok, depth)
}

func decodeFromToken(dec *json.Decoder, tok json.Token, depth int) (Value, error) {
	switch t := tok.(type) {
	case nil:
		return Null(), nil
	case bool:
		return Bool(t), nil
	case string:
		return String(t), nil
	case json.Number:
		if err := decimal.ValidateJSONNumber(t.String()); err != nil {
			return Value{}, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
		}
		return Value{Kind: KindNumber, Num: t}, nil
	case json.Delim:
		switch t {
		case '[':
			items := make([]Value, 0)
			for dec.More() {
				elem, err := decodeNode(dec, depth+1)
				if err != nil {
					return Value{}, err
				}
				items = append(items, elem)
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return Value{}, fmt.Errorf("%w: expected ']'", ErrInvalidJSON)
			}
			return Array(items), nil
		case '{':
			fields := make([]Field, 0)
			index := make(map[string]int)
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return Value{}, fmt.Errorf("%w: reading object key: %v", ErrInvalidJSON, err)
				}
				key, ok := keyTok.(string)
				if !ok {
					return Value{}, fmt.Errorf("%w: object key must be string", ErrInvalidJSON)
				}
				val, err := decodeNode(dec, depth+1)
				if err != nil {
					return Value{}, err
				}
				if existingIdx, dup := index[key]; dup {
					fields[existingIdx] = Field{Key: key, Val: val}
				} else {
					index[key] = len(fields)
					fields = append(fields, Field{Key: key, Val: val})
				}
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return Value{}, fmt.Errorf("%w: expected '}'", ErrInvalidJSON)
			}
			return Object(fields), nil
		default:
			return Value{}, fmt.Errorf("%w: unexpected delimiter %q", ErrInvalidJSON, rune(t))
		}
	default:
		return Value{}, fmt.Errorf("%w: unsupported token %T", ErrInvalidJSON, tok)
	}
}

type boundedWriter struct {
	buf bytes.Buffer
	max int
	err error
}

func (bw *boundedWriter) Write(p []byte) (int, error) {
	if bw.err != nil {
		return 0, bw.err
	}
	if bw.max > 0 && bw.buf.Len()+len(p) > bw.max {
		bw.err = fmt.Errorf("%w: encoded JSON exceeds %d bytes", ErrOutputTooLarge, bw.max)
		return 0, bw.err
	}
	return bw.buf.Write(p)
}

func (bw *boundedWriter) WriteByte(c byte) error {
	if bw.err != nil {
		return bw.err
	}
	if bw.max > 0 && bw.buf.Len()+1 > bw.max {
		bw.err = fmt.Errorf("%w: encoded JSON exceeds %d bytes", ErrOutputTooLarge, bw.max)
		return bw.err
	}
	return bw.buf.WriteByte(c)
}

func (bw *boundedWriter) WriteString(s string) (int, error) {
	if bw.err != nil {
		return 0, bw.err
	}
	if bw.max > 0 && bw.buf.Len()+len(s) > bw.max {
		bw.err = fmt.Errorf("%w: encoded JSON exceeds %d bytes", ErrOutputTooLarge, bw.max)
		return 0, bw.err
	}
	return bw.buf.WriteString(s)
}

// EncodeJSON serializes Value into deterministic JSON bytes preserving exact field order and json.Number literals.
func EncodeJSON(v Value, pretty bool) ([]byte, error) {
	return EncodeJSONBounded(v, pretty, 0)
}

// EncodeJSONBounded serializes Value into JSON while enforcing an upper bound when maxBytes > 0.
func EncodeJSONBounded(v Value, pretty bool, maxBytes int) ([]byte, error) {
	bw := &boundedWriter{max: maxBytes}
	if err := writeJSON(bw, v, pretty, 0); err != nil {
		return nil, err
	}
	if bw.err != nil {
		return nil, bw.err
	}
	return bw.buf.Bytes(), nil
}

type jsonSink interface {
	Write(p []byte) (int, error)
	WriteByte(c byte) error
	WriteString(s string) (int, error)
}

func writeJSON(buf jsonSink, v Value, pretty bool, indent int) error {
	switch v.Kind {
	case KindNull:
		buf.WriteString("null")
	case KindBool:
		if v.Bool {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case KindNumber:
		s := v.Num.String()
		if err := decimal.ValidateJSONNumber(s); err != nil {
			return err
		}
		buf.WriteString(s)
	case KindString:
		writeJSONString(buf, v.Str)
	case KindArray:
		if len(v.Arr) == 0 {
			buf.WriteString("[]")
			return nil
		}
		buf.WriteByte('[')
		for i, elem := range v.Arr {
			if i > 0 {
				buf.WriteByte(',')
			}
			if pretty {
				buf.WriteByte('\n')
				writeIndent(buf, indent+1)
			}
			if err := writeJSON(buf, elem, pretty, indent+1); err != nil {
				return err
			}
		}
		if pretty {
			buf.WriteByte('\n')
			writeIndent(buf, indent)
		}
		buf.WriteByte(']')
	case KindObject:
		if len(v.Fields) == 0 {
			buf.WriteString("{}")
			return nil
		}
		buf.WriteByte('{')
		for i, f := range v.Fields {
			if i > 0 {
				buf.WriteByte(',')
			}
			if pretty {
				buf.WriteByte('\n')
				writeIndent(buf, indent+1)
			}
			writeJSONString(buf, f.Key)
			if pretty {
				buf.WriteString(": ")
			} else {
				buf.WriteByte(':')
			}
			if err := writeJSON(buf, f.Val, pretty, indent+1); err != nil {
				return err
			}
		}
		if pretty {
			buf.WriteByte('\n')
			writeIndent(buf, indent)
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("unsupported IR kind %v", v.Kind)
	}
	return nil
}

func writeIndent(buf jsonSink, level int) {
	for i := 0; i < level; i++ {
		_, _ = buf.WriteString("  ")
	}
}

const hexDigits = "0123456789abcdef"

func writeJSONString(buf jsonSink, s string) {
	_ = buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' {
				i++
				continue
			}
			if start < i {
				_, _ = buf.WriteString(s[start:i])
			}
			switch b {
			case '\\', '"':
				_ = buf.WriteByte('\\')
				_ = buf.WriteByte(b)
			case '\b':
				_, _ = buf.WriteString(`\b`)
			case '\f':
				_, _ = buf.WriteString(`\f`)
			case '\n':
				_, _ = buf.WriteString(`\n`)
			case '\r':
				_, _ = buf.WriteString(`\r`)
			case '\t':
				_, _ = buf.WriteString(`\t`)
			default:
				_, _ = buf.WriteString(`\u00`)
				_ = buf.WriteByte(hexDigits[b>>4])
				_ = buf.WriteByte(hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				_, _ = buf.WriteString(s[start:i])
			}
			_, _ = buf.WriteString("\xef\xbf\xbd")
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				_, _ = buf.WriteString(s[start:i])
			}
			_, _ = buf.WriteString(`\u202`)
			_ = buf.WriteByte(hexDigits[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		_, _ = buf.WriteString(s[start:])
	}
	_ = buf.WriteByte('"')
}
