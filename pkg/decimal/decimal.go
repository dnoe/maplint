package decimal

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

const (
	MaxDecimalLen = 64
	MaxDecimalExp = 300
	MaxScale      = 18
	MaxBigIntBits = 4096

	RoundHalfUp   = "half_up"
	RoundHalfEven = "half_even"
	RoundFloor    = "floor"
	RoundCeil     = "ceil"
	RoundTrunc    = "trunc"
)

var (
	ErrInvalidNumber   = errors.New("invalid exact decimal value")
	ErrDivisionByZero  = errors.New("decimal division by zero")
	ErrInvalidScale    = errors.New("invalid decimal scale")
	ErrInvalidRounding = errors.New("invalid decimal rounding mode")
	ErrIntegerOverflow = errors.New("integer overflow in exact decimal conversion")
	ErrNumberTooLarge  = errors.New("decimal magnitude exceeds limit")

	bigOne        = big.NewInt(1)
	pow10Table    [MaxScale + 1]*big.Int
	pow10RatTable [MaxScale + 1]*big.Rat
)

func init() {
	ten := big.NewInt(10)
	cur := big.NewInt(1)
	for i := 0; i <= MaxScale; i++ {
		v := new(big.Int).Set(cur)
		pow10Table[i] = v
		pow10RatTable[i] = new(big.Rat).SetInt(v)
		cur.Mul(cur, ten)
	}
}

// ValidateRat bounds exact rational numerator/denominator bit sizes to prevent exponential big.Int allocations.
func ValidateRat(r *big.Rat) error {
	if r == nil {
		return fmt.Errorf("%w: nil rational", ErrInvalidNumber)
	}
	if r.Num().BitLen() > MaxBigIntBits || r.Denom().BitLen() > MaxBigIntBits {
		return fmt.Errorf("%w: bit length exceeds %d", ErrNumberTooLarge, MaxBigIntBits)
	}
	return nil
}

// Parse converts a scalar value (json.Number, string, int, int64, uint64, *big.Rat)
// into an exact *big.Rat with bounded mantissa length and exponent magnitude.
func Parse(v any) (*big.Rat, error) {
	switch x := v.(type) {
	case *big.Rat:
		if x == nil {
			return nil, fmt.Errorf("%w: nil rational", ErrInvalidNumber)
		}
		return new(big.Rat).Set(x), nil
	case int:
		return new(big.Rat).SetInt64(int64(x)), nil
	case int64:
		return new(big.Rat).SetInt64(x), nil
	case uint64:
		var r big.Rat
		r.SetFrac(new(big.Int).SetUint64(x), big.NewInt(1))
		return &r, nil
	case json.Number:
		return parseString(x.String())
	case string:
		return parseString(strings.TrimSpace(x))
	default:
		return nil, fmt.Errorf("%w: non-numeric type %T", ErrInvalidNumber, v)
	}
}

func parseString(raw string) (*big.Rat, error) {
	if raw == "" || len(raw) > MaxDecimalLen {
		return nil, fmt.Errorf("%w: empty or exceeds %d chars", ErrInvalidNumber, MaxDecimalLen)
	}
	if err := ValidateSyntax(raw); err != nil {
		return nil, err
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return nil, fmt.Errorf("%w: malformed decimal %q", ErrInvalidNumber, raw)
	}
	return r, nil
}

// ValidateSyntax checks whether raw is a syntactically valid bounded decimal literal.
func ValidateSyntax(raw string) error {
	if raw == "" || len(raw) > MaxDecimalLen {
		return fmt.Errorf("%w: empty or exceeds %d chars", ErrInvalidNumber, MaxDecimalLen)
	}
	s := raw
	if s[0] == '+' || s[0] == '-' {
		s = s[1:]
	}
	if s == "" {
		return fmt.Errorf("%w: sign only", ErrInvalidNumber)
	}
	mantissa := s
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expStr := s[idx+1:]
		if expStr == "" {
			return fmt.Errorf("%w: missing exponent", ErrInvalidNumber)
		}
		expVal, err := strconv.Atoi(expStr)
		if err != nil || expVal > MaxDecimalExp || expVal < -MaxDecimalExp {
			return fmt.Errorf("%w: exponent out of bounds [-%d, %d]", ErrInvalidNumber, MaxDecimalExp, MaxDecimalExp)
		}
	}
	if mantissa == "" || mantissa == "." {
		return fmt.Errorf("%w: empty mantissa", ErrInvalidNumber)
	}
	dots := 0
	digits := 0
	for i := 0; i < len(mantissa); i++ {
		ch := mantissa[i]
		switch {
		case ch >= '0' && ch <= '9':
			digits++
		case ch == '.':
			dots++
			if dots > 1 {
				return fmt.Errorf("%w: multiple decimal points", ErrInvalidNumber)
			}
		default:
			return fmt.Errorf("%w: unexpected character %q", ErrInvalidNumber, ch)
		}
	}
	if digits == 0 {
		return fmt.Errorf("%w: no digits in mantissa", ErrInvalidNumber)
	}
	return nil
}

// ValidateJSONNumber checks whether raw conforms strictly to RFC 8259 section 6
// ([ minus ] int [ frac ] [ exp ]) within MaxDecimalLen and MaxDecimalExp bounds.
func ValidateJSONNumber(raw string) error {
	if raw == "" || len(raw) > MaxDecimalLen {
		return fmt.Errorf("%w: empty or exceeds %d chars", ErrInvalidNumber, MaxDecimalLen)
	}
	i := 0
	if raw[i] == '-' {
		i++
		if i >= len(raw) {
			return fmt.Errorf("%w: sign only", ErrInvalidNumber)
		}
	}
	if i >= len(raw) {
		return fmt.Errorf("%w: missing integer digits", ErrInvalidNumber)
	}
	if raw[i] == '0' {
		i++
		if i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			return fmt.Errorf("%w: leading zero in JSON number", ErrInvalidNumber)
		}
	} else if raw[i] >= '1' && raw[i] <= '9' {
		i++
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	} else {
		return fmt.Errorf("%w: invalid integer start %q", ErrInvalidNumber, raw[i])
	}
	if i < len(raw) && raw[i] == '.' {
		i++
		if i >= len(raw) || raw[i] < '0' || raw[i] > '9' {
			return fmt.Errorf("%w: decimal point must be followed by digits", ErrInvalidNumber)
		}
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	}
	if i < len(raw) && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		expStart := i
		if i < len(raw) && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		digitStart := i
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == digitStart {
			return fmt.Errorf("%w: missing exponent digits", ErrInvalidNumber)
		}
		expVal, err := strconv.Atoi(raw[expStart:i])
		if err != nil || expVal > MaxDecimalExp || expVal < -MaxDecimalExp {
			return fmt.Errorf("%w: exponent out of bounds [-%d, %d]", ErrInvalidNumber, MaxDecimalExp, MaxDecimalExp)
		}
	}
	if i != len(raw) {
		return fmt.Errorf("%w: unexpected trailing character %q", ErrInvalidNumber, raw[i])
	}
	return nil
}

func Add(a, b *big.Rat) *big.Rat {
	return new(big.Rat).Add(a, b)
}

func Sub(a, b *big.Rat) *big.Rat {
	return new(big.Rat).Sub(a, b)
}

func Mul(a, b *big.Rat) *big.Rat {
	return new(big.Rat).Mul(a, b)
}

func Div(a, b *big.Rat) (*big.Rat, error) {
	if b.Sign() == 0 {
		return nil, ErrDivisionByZero
	}
	return new(big.Rat).Quo(a, b), nil
}

func Abs(a *big.Rat) *big.Rat {
	return new(big.Rat).Abs(a)
}

func NormalizeRoundingMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", RoundHalfUp:
		return RoundHalfUp, nil
	case RoundHalfEven, "bankers":
		return RoundHalfEven, nil
	case RoundFloor:
		return RoundFloor, nil
	case RoundCeil:
		return RoundCeil, nil
	case RoundTrunc, "down":
		return RoundTrunc, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidRounding, mode)
	}
}

// RoundToInt rounds an exact rational r to an integer *big.Int using the specified mode.
func RoundToInt(r *big.Rat, mode string) (*big.Int, error) {
	if err := ValidateRat(r); err != nil {
		return nil, err
	}
	m, err := NormalizeRoundingMode(mode)
	if err != nil {
		return nil, err
	}
	num := r.Num()
	den := r.Denom()
	if den.Cmp(bigOne) == 0 {
		return new(big.Int).Set(num), nil
	}

	sign := num.Sign()
	absNum := new(big.Int).Abs(num)
	q := new(big.Int)
	rem := new(big.Int)
	q.QuoRem(absNum, den, rem)

	if rem.Sign() == 0 {
		if sign < 0 {
			q.Neg(q)
		}
		return q, nil
	}

	twoRem := new(big.Int).Lsh(rem, 1)
	cmpHalf := twoRem.Cmp(den)
	inc := false

	switch m {
	case RoundTrunc:
		inc = false
	case RoundHalfUp:
		inc = cmpHalf >= 0
	case RoundHalfEven:
		if cmpHalf > 0 {
			inc = true
		} else if cmpHalf == 0 {
			inc = q.Bit(0) == 1
		}
	case RoundFloor:
		if sign < 0 {
			inc = true
		}
	case RoundCeil:
		if sign > 0 {
			inc = true
		}
	}

	if inc {
		q.Add(q, bigOne)
	}
	if sign < 0 {
		q.Neg(q)
	}
	return q, nil
}

func pow10Int(scale int) (*big.Int, error) {
	if scale < 0 || scale > MaxScale {
		return nil, fmt.Errorf("%w: %d (must be 0..%d)", ErrInvalidScale, scale, MaxScale)
	}
	return pow10Table[scale], nil
}

// Round rounds r to scale decimal places and returns the rounded *big.Rat.
func Round(r *big.Rat, scale int, mode string) (*big.Rat, error) {
	if err := ValidateRat(r); err != nil {
		return nil, err
	}
	factor, err := pow10Int(scale)
	if err != nil {
		return nil, err
	}
	scaled := new(big.Rat).Mul(r, pow10RatTable[scale])
	roundedInt, err := RoundToInt(scaled, mode)
	if err != nil {
		return nil, err
	}
	out := new(big.Rat).SetFrac(roundedInt, factor)
	return out, nil
}

// FormatFixed formats r to an exact fixed-scale decimal string (e.g. scale=2 -> "19.99" or "-0.05").
func FormatFixed(r *big.Rat, scale int, mode string) (string, error) {
	if err := ValidateRat(r); err != nil {
		return "", err
	}
	if scale < 0 || scale > MaxScale {
		return "", fmt.Errorf("%w: %d (must be 0..%d)", ErrInvalidScale, scale, MaxScale)
	}
	scaled := new(big.Rat).Mul(r, pow10RatTable[scale])
	roundedInt, err := RoundToInt(scaled, mode)
	if err != nil {
		return "", err
	}
	return formatScaledInt(roundedInt, scale), nil
}

func formatScaledInt(v *big.Int, scale int) string {
	if scale <= 0 {
		return v.String()
	}
	neg := v.Sign() < 0
	absStr := new(big.Int).Abs(v).String()
	if len(absStr) <= scale {
		absStr = strings.Repeat("0", scale-len(absStr)+1) + absStr
	}
	split := len(absStr) - scale
	res := absStr[:split] + "." + absStr[split:]
	if neg {
		return "-" + res
	}
	return res
}

// FormatNormalized formats r cleanly as a JSON number string with up to maxScale fractional digits,
// stripping unnecessary trailing fractional zeros (e.g., 20.00 -> "20", 19.50 -> "19.5").
func FormatNormalized(r *big.Rat, maxScale int) (json.Number, error) {
	if err := ValidateRat(r); err != nil {
		return "", err
	}
	if r.IsInt() {
		s := r.Num().String()
		if len(s) > MaxDecimalLen {
			return "", fmt.Errorf("%w: formatted length exceeds %d digits", ErrNumberTooLarge, MaxDecimalLen)
		}
		return json.Number(s), nil
	}
	if maxScale < 0 || maxScale > MaxScale {
		maxScale = MaxScale
	}
	s, err := FormatFixed(r, maxScale, RoundHalfUp)
	if err != nil {
		return "", err
	}
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "-0" {
		s = "0"
	}
	if len(s) > MaxDecimalLen {
		return "", fmt.Errorf("%w: formatted length exceeds %d digits", ErrNumberTooLarge, MaxDecimalLen)
	}
	if err := ValidateJSONNumber(s); err != nil {
		return "", fmt.Errorf("%w: %v", ErrNumberTooLarge, err)
	}
	return json.Number(s), nil
}

// ToMinorUnits scales r by 10^scale, rounds according to mode, and returns an exact int64.
func ToMinorUnits(r *big.Rat, scale int, mode string) (int64, error) {
	if err := ValidateRat(r); err != nil {
		return 0, err
	}
	if scale < 0 || scale > MaxScale {
		return 0, fmt.Errorf("%w: %d (must be 0..%d)", ErrInvalidScale, scale, MaxScale)
	}
	scaled := new(big.Rat).Mul(r, pow10RatTable[scale])
	rounded, err := RoundToInt(scaled, mode)
	if err != nil {
		return 0, err
	}
	if !rounded.IsInt64() {
		return 0, ErrIntegerOverflow
	}
	val := rounded.Int64()
	if val == math.MinInt64 && rounded.Cmp(big.NewInt(math.MinInt64)) < 0 {
		return 0, ErrIntegerOverflow
	}
	return val, nil
}

// FromMinorUnits converts an exact int64 minor-unit amount (such as cents when scale=2) into a fixed decimal string.
func FromMinorUnits(units int64, scale int) (string, error) {
	if scale < 0 || scale > MaxScale {
		return "", fmt.Errorf("%w: %d", ErrInvalidScale, scale)
	}
	return formatScaledInt(big.NewInt(units), scale), nil
}

// ValuesEqual compares two JSON scalar values without float arithmetic.
// Numbers compare by exact mathematical value (19.99 == 19.990 == 1.999e1), while "1" != 1.
func ValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch x := a.(type) {
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number, int, int64, uint64, *big.Rat:
		switch b.(type) {
		case json.Number, int, int64, uint64, *big.Rat:
		default:
			return false
		}
		ra, errA := Parse(a)
		rb, errB := Parse(b)
		if errA != nil || errB != nil {
			return false
		}
		return ra.Cmp(rb) == 0
	default:
		return false
	}
}
