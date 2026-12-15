package decimal

import (
	"errors"
	"math/big"
	"testing"
)

func FuzzDecimalParseAndRound(f *testing.F) {
	f.Add("19.99", "3", "half_up", 2)
	f.Add("-0.005", "2.5", "half_even", 2)
	f.Add("1e300", "1e-300", "floor", 4)
	f.Add("1e301", "0", "ceil", 0)
	f.Add("99999999999999999999.123456789", "0", "trunc", 6)
	f.Add("0.00", "0.0", "bankers", 18)
	f.Add("-0", "1.23e+5", "down", -1)
	f.Add("NaN", "Inf", "", 2)

	f.Fuzz(func(t *testing.T, aStr, bStr, mode string, scale int) {
		if len(aStr) > 128 || len(bStr) > 128 || len(mode) > 32 {
			return
		}
		_ = ValidateSyntax(aStr)
		_ = ValidateJSONNumber(aStr)
		_, _ = NormalizeRoundingMode(mode)

		a, errA := Parse(aStr)
		b, errB := Parse(bStr)
		if errA != nil || errB != nil {
			return
		}
		if err := ValidateRat(a); err != nil {
			return
		}
		if err := ValidateRat(b); err != nil {
			return
		}

		sum := Add(a, b)
		diff := Sub(a, b)
		prod := Mul(a, b)
		absA := Abs(a)
		if absA.Sign() < 0 {
			t.Fatalf("Abs(%v) < 0: %v", a, absA)
		}

		q, derr := Div(a, b)
		if b.Sign() == 0 {
			if !errors.Is(derr, ErrDivisionByZero) {
				t.Fatalf("Div by zero returned %v, want ErrDivisionByZero", derr)
			}
		} else if derr != nil {
			t.Fatalf("Div(%v, %v) unexpected error: %v", a, b, derr)
		} else {
			_ = q
		}

		if normMode, merr := NormalizeRoundingMode(mode); merr == nil {
			_, _ = RoundToInt(sum, normMode)
			_, _ = RoundToInt(diff, normMode)
			_, _ = RoundToInt(prod, normMode)
			sc := scale
			if sc < -5 || sc > 25 {
				sc %= 25
			}
			r, rerr := Round(a, sc, normMode)
			if sc >= 0 && sc <= MaxScale && ValidateRat(a) == nil {
				// Round should either succeed or return ErrNumberTooLarge on huge bitlens.
				if rerr == nil && r != nil {
					_, _ = FormatFixed(r, sc, normMode)
				}
			}
		}

		// Extreme denominator/exponent must fail ValidateRat.
		huge := new(big.Rat).SetFrac(new(big.Int).Lsh(big.NewInt(1), MaxBigIntBits+10), big.NewInt(3))
		if ValidateRat(huge) == nil {
			t.Fatalf("ValidateRat allowed >%d bits", MaxBigIntBits)
		}
	})
}
