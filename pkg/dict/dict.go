package dict

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/dnoe/maplint/pkg/ir"
)

const (
	MaxTableNameLen = 64
	MaxKeyLen       = 256
)

var (
	ErrInvalidDictionary = errors.New("invalid crosswalk dictionary")
	ErrTableNotFound     = errors.New("crosswalk table not found")
	ErrUnmappedKey       = errors.New("unmapped crosswalk key")
	ErrFieldNotFound     = errors.New("crosswalk entry field not found")
)

var tableNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// UnmappedKeyError surfaces structured metadata when strict lookup() misses so callers
// can apply route-level unmapped_policy (e.g. HTTP 422 vs 200 drop) and increment counters.
type UnmappedKeyError struct {
	Table string
	Key   string
	Field string
}

func (e *UnmappedKeyError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("%s: table=%q key=%q field=%q", ErrUnmappedKey.Error(), e.Table, e.Key, e.Field)
	}
	return fmt.Sprintf("%s: table=%q key=%q", ErrUnmappedKey.Error(), e.Table, e.Key)
}

func (e *UnmappedKeyError) Unwrap() error { return ErrUnmappedKey }

// Table holds an exact key -> ir.Value crosswalk map (scalar or structured object values).
type Table struct {
	Name    string
	Entries map[string]ir.Value
}

// Catalog layers route-inline Tier 1 maps over tenant-shared Tier 2 dictionaries.
type Catalog struct {
	Inline map[string]Table
	Shared map[string]Table
}

func ValidateTableName(name string) error {
	if !tableNameRE.MatchString(name) {
		return fmt.Errorf("%w: invalid table name %q (must match %s)", ErrInvalidDictionary, name, tableNameRE.String())
	}
	return nil
}

// ParseTable decodes a JSON object value into a validated Table and reports total entry count.
func ParseTable(name string, obj ir.Value, maxEntries int) (Table, error) {
	if err := ValidateTableName(name); err != nil {
		return Table{}, err
	}
	if obj.Kind != ir.KindObject {
		return Table{}, fmt.Errorf("%w: table %q must be a JSON object", ErrInvalidDictionary, name)
	}
	if maxEntries > 0 && len(obj.Fields) > maxEntries {
		return Table{}, fmt.Errorf("%w: table %q has %d entries (exceeds limit %d)", ErrInvalidDictionary, name, len(obj.Fields), maxEntries)
	}
	entries := make(map[string]ir.Value, len(obj.Fields))
	for _, f := range obj.Fields {
		if len(f.Key) > MaxKeyLen {
			return Table{}, fmt.Errorf("%w: key in table %q exceeds %d bytes", ErrInvalidDictionary, name, MaxKeyLen)
		}
		entries[f.Key] = f.Val
	}
	return Table{Name: name, Entries: entries}, nil
}

// ParseInlineMaps parses a route's Tier 1 `"maps": { "uom": {...}, "partners": {...} }` block
// enforcing total entry count cap across all inline maps.
func ParseInlineMaps(obj ir.Value, maxTotalEntries int) (map[string]Table, int, error) {
	if obj.Kind == ir.KindNull {
		return nil, 0, nil
	}
	if obj.Kind != ir.KindObject {
		return nil, 0, fmt.Errorf("%w: maps must be a JSON object of tables", ErrInvalidDictionary)
	}
	out := make(map[string]Table, len(obj.Fields))
	total := 0
	for _, f := range obj.Fields {
		tbl, err := ParseTable(f.Key, f.Val, 0)
		if err != nil {
			return nil, 0, err
		}
		total += len(tbl.Entries)
		if maxTotalEntries > 0 && total > maxTotalEntries {
			return nil, 0, fmt.Errorf("%w: inline maps total entries %d exceeds limit %d", ErrInvalidDictionary, total, maxTotalEntries)
		}
		out[f.Key] = tbl
	}
	return out, total, nil
}

// LookupStrict resolves key (and optional nested object field) from Inline first, then Shared.
// Returns *UnmappedKeyError if the table, key, or requested sub-field does not exist.
func (c Catalog) LookupStrict(table, key, field string) (ir.Value, error) {
	val, foundTable, foundKey := c.find(table, key)
	if !foundTable || !foundKey {
		return ir.Value{}, &UnmappedKeyError{Table: table, Key: key, Field: field}
	}
	if field == "" {
		return val, nil
	}
	sub, ok := extractField(val, field)
	if !ok {
		return ir.Value{}, &UnmappedKeyError{Table: table, Key: key, Field: field}
	}
	return sub, nil
}

// LookupOr returns fallback if the table, key, or sub-field is absent.
func (c Catalog) LookupOr(table, key string, fallback ir.Value, field string) ir.Value {
	val, foundTable, foundKey := c.find(table, key)
	if !foundTable || !foundKey {
		return fallback
	}
	if field == "" {
		return val
	}
	sub, ok := extractField(val, field)
	if !ok {
		return fallback
	}
	return sub
}

// LookupPass returns the mapped value when found, or the original key as ir.String when unmapped.
func (c Catalog) LookupPass(table, key string) ir.Value {
	val, foundTable, foundKey := c.find(table, key)
	if !foundTable || !foundKey {
		return ir.String(key)
	}
	return val
}

func (c Catalog) find(table, key string) (val ir.Value, foundTable bool, foundKey bool) {
	if c.Inline != nil {
		if t, ok := c.Inline[table]; ok {
			foundTable = true
			if v, exists := t.Entries[key]; exists {
				return v, true, true
			}
		}
	}
	if c.Shared != nil {
		if t, ok := c.Shared[table]; ok {
			foundTable = true
			if v, exists := t.Entries[key]; exists {
				return v, true, true
			}
		}
	}
	return ir.Value{}, foundTable, false
}

func extractField(v ir.Value, dottedField string) (ir.Value, bool) {
	cur := v
	for _, seg := range strings.Split(dottedField, ".") {
		if seg == "" {
			return ir.Value{}, false
		}
		next, ok := cur.Get(seg)
		if !ok {
			return ir.Value{}, false
		}
		cur = next
	}
	return cur, true
}
