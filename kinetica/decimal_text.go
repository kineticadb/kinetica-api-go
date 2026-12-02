package kinetica

import (
	"math"
	"math/big"
	"strings"
	"unicode"
)

// This file holds the arbitrary-precision decimal arithmetic that the shard
// key relies on. A decimal key value is encoded from its text, parsed
// exactly and rounded half up. Parsing through a float64 instead loses
// exactness: 1.005 at scale 2 is 101 rounded half up as a decimal, but 100
// through a float64, whose nearest value is just below 1.005.

// legacyDecimalPrecision and legacyDecimalScale are the default decimal
// precision and scale (DefaultDecimalPrecision, DefaultDecimalScale), the
// only column type the "legacy" decimal range applies to.
const (
	legacyDecimalPrecision = 18
	legacyDecimalScale     = 4
)

// decimalNumber is a decimal held as an unscaled integer and a scale:
// unscaled × 10^-scale.
type decimalNumber struct {
	unscaled *big.Int
	scale    int64
}

var (
	bigOne      = big.NewInt(1)
	bigTwo      = big.NewInt(2)
	bigTen      = big.NewInt(10)
	bigLongMin  = big.NewInt(math.MinInt64)
	bigLongMax  = big.NewInt(math.MaxInt64)
	bigULongMax = new(big.Int).SetUint64(math.MaxUint64)
)

// pow10 returns 10^exponent.
func pow10(exponent int64) *big.Int {
	return new(big.Int).Exp(bigTen, big.NewInt(exponent), nil)
}

// digitCount returns the number of decimal digits in value's magnitude (so
// 0 has one).
func digitCount(value *big.Int) int {
	s := value.String()
	if value.Sign() < 0 {
		return len(s) - 1
	}
	return len(s)
}

// decimalDigitValue returns the value of r as a decimal digit, and whether
// r is one: an ASCII digit, or a decimal digit (Unicode category Nd) of the
// Basic Multilingual Plane.
//
// A digit outside the Basic Multilingual Plane is refused. Unicode encodes
// every decimal digit in a run of ten from 0 to 9, which is what gives the
// value of a non-ASCII one.
func decimalDigitValue(r rune) (int, bool) {
	if '0' <= r && r <= '9' {
		return int(r - '0'), true
	}
	if r <= unicode.MaxLatin1 || r > 0xFFFF {
		return 0, false
	}
	for _, rng := range unicode.Nd.R16 {
		if rune(rng.Lo) <= r && r <= rune(rng.Hi) {
			return int(r-rune(rng.Lo)) % 10, true
		}
	}
	return 0, false
}

// asciiDigits returns text as ASCII digits when every rune of it is a digit
// by decimalDigitValue, and whether it is (an empty text is not).
func asciiDigits(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		d, ok := decimalDigitValue(r)
		if !ok {
			return "", false
		}
		b.WriteByte(byte('0' + d))
	}
	return b.String(), true
}

// parseExponentText parses the exponent of a decimal string: an optional
// sign, then at least one digit, with no more than ten digits after any
// leading zeros, fitting in an int.
func parseExponentText(text string) (int64, bool) {
	negative := false
	if text != "" && (text[0] == '+' || text[0] == '-') {
		negative = text[0] == '-'
		text = text[1:]
	}
	digits, ok := asciiDigits(text)
	if !ok {
		return 0, false
	}
	digits = strings.TrimLeft(digits, "0")
	if len(digits) > 10 {
		return 0, false
	}
	var exponent int64
	for i := 0; i < len(digits); i++ {
		exponent = exponent*10 + int64(digits[i]-'0')
	}
	if negative {
		exponent = -exponent
	}
	if exponent < math.MinInt32 || exponent > math.MaxInt32 {
		return 0, false
	}
	return exponent, true
}

// parseDecimalText parses text as a decimal, and reports false where it is
// not one. It accepts an optional sign, digits with at most one decimal
// point (at least one digit in all), and an optional exponent: no
// whitespace, no "_", no "NaN" or "Infinity". It takes any decimal digit of
// the Basic Multilingual Plane, not only ASCII ones, and the scale must fit
// in 32 bits.
func parseDecimalText(text string) (decimalNumber, bool) {
	negative := false
	rest := text
	if rest != "" && (rest[0] == '-' || rest[0] == '+') {
		negative = rest[0] == '-'
		rest = rest[1:]
	}

	significand, exponent := rest, int64(0)
	if at := strings.IndexAny(rest, "eE"); at >= 0 {
		var ok bool
		significand = rest[:at]
		if exponent, ok = parseExponentText(rest[at+1:]); !ok {
			return decimalNumber{}, false
		}
	}

	var digits strings.Builder
	digits.Grow(len(significand))
	var fractionDigits int64
	seenPoint := false
	for _, r := range significand {
		if r == '.' && !seenPoint {
			seenPoint = true
			continue
		}
		d, ok := decimalDigitValue(r)
		if !ok {
			return decimalNumber{}, false
		}
		digits.WriteByte(byte('0' + d))
		if seenPoint {
			fractionDigits++
		}
	}
	if digits.Len() == 0 {
		return decimalNumber{}, false
	}

	// The scale must fit in 32 bits.
	scale := fractionDigits - exponent
	if scale < math.MinInt32 || scale > math.MaxInt32 {
		return decimalNumber{}, false
	}

	unscaled, ok := new(big.Int).SetString(digits.String(), 10)
	if !ok {
		return decimalNumber{}, false
	}
	if negative {
		unscaled.Neg(unscaled)
	}
	return decimalNumber{unscaled: unscaled, scale: scale}, true
}

// rescaledHalfUp returns the unscaled value of d at scale, rounded half up,
// or false when the result would have more than maxDigits digits.
//
// The digit cap only spares building a number that is about to be rejected
// for its length, which an exponent such as 1e999999999 would make enormous;
// it does not change which values are accepted.
func (d decimalNumber) rescaledHalfUp(scale int64, maxDigits int) (*big.Int, bool) {
	if d.unscaled.Sign() == 0 {
		return new(big.Int), true
	}
	digits := int64(digitCount(d.unscaled))
	shift := scale - d.scale
	if shift >= 0 {
		if digits+shift > int64(maxDigits) {
			return nil, false
		}
		return new(big.Int).Mul(d.unscaled, pow10(shift)), true
	}

	drop := -shift
	if drop > digits {
		// Less than a tenth in magnitude, so rounding half up gives zero.
		return new(big.Int), true
	}
	divisor := pow10(drop)
	magnitude := new(big.Int).Abs(d.unscaled)
	quotient, remainder := new(big.Int).QuoRem(magnitude, divisor, new(big.Int))
	if remainder.Mul(remainder, bigTwo).Cmp(divisor) >= 0 {
		quotient.Add(quotient, bigOne)
	}
	if d.unscaled.Sign() < 0 {
		quotient.Neg(quotient)
	}
	return quotient, true
}

// rescaledExactly returns d at scale, or false where digits other than zero
// would be dropped.
func (d decimalNumber) rescaledExactly(scale int64) (decimalNumber, bool) {
	shift := scale - d.scale
	if shift >= 0 {
		return decimalNumber{unscaled: new(big.Int).Mul(d.unscaled, pow10(shift)), scale: scale}, true
	}
	quotient, remainder := new(big.Int).QuoRem(d.unscaled, pow10(-shift), new(big.Int))
	if remainder.Sign() != 0 {
		return decimalNumber{}, false
	}
	return decimalNumber{unscaled: quotient, scale: scale}, true
}

// plainString returns the decimal's text with no exponent, for a
// non-negative scale.
func (d decimalNumber) plainString() string {
	digits := new(big.Int).Abs(d.unscaled).String()
	sign := ""
	if d.unscaled.Sign() < 0 {
		sign = "-"
	}
	scale := int(max(d.scale, 0))
	if scale == 0 {
		return sign + digits
	}
	if len(digits) < scale+1 {
		digits = strings.Repeat("0", scale+1-len(digits)) + digits
	}
	return sign + digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
}

// isSupportedLegacyValue reports whether d is a decimal(18,4) value that
// still fits the 8 bytes such a column used before 12-byte decimals, though
// it has 19 digits.
func (d decimalNumber) isSupportedLegacyValue(precision, scale int) bool {
	if precision != legacyDecimalPrecision || scale != legacyDecimalScale {
		return false
	}
	// value ∈ [math.MinInt64, math.MaxInt64] × 10^-4, compared exactly:
	// value × 10^4 against the long range, scaled to a common exponent.
	shift := int64(legacyDecimalScale) - d.scale
	value, minimum, maximum := d.unscaled, bigLongMin, bigLongMax
	if shift >= 0 {
		value = new(big.Int).Mul(d.unscaled, pow10(shift))
	} else {
		factor := pow10(-shift)
		minimum = new(big.Int).Mul(bigLongMin, factor)
		maximum = new(big.Int).Mul(bigLongMax, factor)
	}
	return value.Cmp(minimum) >= 0 && value.Cmp(maximum) <= 0
}

// parseDecimalValue reads a decimal key value: text scaled to scale,
// rounded half up, as an unscaled integer, or false where there is no
// value, that is when the text is not a number or has more than precision
// digits at that scale (unless it is a legacy decimal(18,4) value).
func parseDecimalValue(text string, precision, scale int) (*big.Int, bool) {
	decimal, ok := parseDecimalText(text)
	if !ok {
		return nil, false
	}
	// A legacy value can have one digit more than its precision.
	unscaled, ok := decimal.rescaledHalfUp(int64(scale), precision+1)
	if !ok {
		return nil, false
	}
	if digitCount(unscaled) > precision && !decimal.isSupportedLegacyValue(precision, scale) {
		return nil, false
	}
	return unscaled, true
}

// numberTextAtScale converts a number to a decimal column's text: the text
// of number (itself the text of an integer, or of a finite double as
// formatDouble writes it) at scale, or false where the number has digits
// beyond the scale. At a scale above 0 the zeros ending the text are left
// out: 120 at scale 2 is "120.".
//
// At scale 0 the zeros are kept, as they are the integer's own: 100 is
// "100", as PutDecimal puts it, so that a record and its key agree.
func numberTextAtScale(number string, scale int) (string, bool) {
	decimal, ok := parseDecimalText(number)
	if !ok {
		return "", false
	}
	if decimal, ok = decimal.rescaledExactly(int64(scale)); !ok {
		return "", false
	}
	plain := decimal.plainString()
	if scale > 0 {
		plain = strings.TrimRight(plain, "0")
	}
	return plain, true
}

// lowBits returns value reduced to its low bits bits (64 or 96), two's
// complement: the low 64 bits, then the next 32.
func lowBits(value *big.Int, bits uint) (uint64, uint32) {
	// Mod is Euclidean, so the result is never negative.
	wrapped := new(big.Int).Mod(value, new(big.Int).Lsh(bigOne, bits))
	low := new(big.Int).And(wrapped, bigULongMax).Uint64()
	high := wrapped.Rsh(wrapped, 64).Uint64() // below 2^32 for up to 96 bits
	return low, uint32(high)
}
