package kinetica

// Text forms of floating point numbers, a double's and a float's as the
// JDK's Double.toString and Float.toString write them from JDK 19 on;
// saturating conversions of a floating point number to an int or a long;
// and case-insensitive string comparison.
//
// The client writes these into its messages and filter expressions in this
// form, not Go's: a fraction is always written (1.0), and E notation is used
// below 10^-3 and from 10^7 on (1.0E7).
//
// The digits are the shortest that identify the number, which Go's own
// formatting already finds, with one more rule: where a single digit would
// do, the two-digit decimal closest to the number is written if that also
// identifies it. That can only differ for a subnormal number, whose few bits
// leave room for more than one such decimal (4.9E-324, where the shortest is
// 5E-324).

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

// equalFoldSimple compares a and b ignoring case: the same length in UTF-16
// units, and each pair of characters equal, or equal in upper case, or equal
// in lower case after that. It uses Go's simple case mappings, so ſ matches
// s and the Kelvin sign matches k, while ß matches nothing but itself.
func equalFoldSimple(a, b string) bool {
	if utf16Len(a) != utf16Len(b) {
		return false
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) != len(rb) {
		return false
	}
	for i, x := range ra {
		y := rb[i]
		if x == y {
			continue
		}
		ux, uy := unicode.ToUpper(x), unicode.ToUpper(y)
		if ux == uy || unicode.ToLower(ux) == unicode.ToLower(uy) {
			continue
		}
		return false
	}
	return true
}

// utf16Len is the length of s in UTF-16 units. Ranging over a string gives
// no surrogate, so every rune has a UTF-16 length.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// formatDouble writes v in a double's text form: NaN, Infinity or
// -Infinity, a zero as 0.0 or -0.0, from 10^-3 up to 10^7 plainly with at
// least one fraction digit, and otherwise in E notation (1.0E7).
func formatDouble(v float64) string {
	m := math.Abs(v)
	var sub *subnormalNumber
	if m != 0 && m < 0x1p-1022 {
		sub = &subnormalNumber{significand: math.Float64bits(m), unitExponent: 1075}
	}
	return formatNumberText(math.IsNaN(v), math.IsInf(v, 0), math.Signbit(v), m == 0,
		strconv.FormatFloat(m, 'e', -1, 64), m >= 1e-3 && m < 1e7, sub)
}

// formatFloat writes v in a float's text form, as formatDouble writes a
// double, from the float's own shortest digits.
func formatFloat(v float32) string {
	m := float32(math.Abs(float64(v)))
	var sub *subnormalNumber
	if m != 0 && m < 0x1p-126 {
		sub = &subnormalNumber{significand: uint64(math.Float32bits(m)), unitExponent: 150}
	}
	shortest := strconv.FormatFloat(float64(m), 'e', -1, 32)
	if m == m && !math.IsInf(float64(m), 0) && m != 0 {
		shortest = evenTie(m, shortest)
	}
	return formatNumberText(v != v, math.IsInf(float64(v), 0), math.Signbit(float64(v)), m == 0,
		shortest, m >= float32(1e-3) && m < float32(1e7), sub)
}

// evenTie returns shortest, Go's shortest form of the float m, unless m lies
// exactly halfway between two decimals of that length that both read back
// as m: then the one whose last digit is even is taken, where Go's
// formatting takes the one above. m's exact value then has one digit more,
// a 5. The shortest form of m as a float64 has those digits when it has,
// and tells which floats to check exactly.
func evenTie(m float32, shortest string) string {
	mantissa, exponent, _ := strings.Cut(shortest, "e")
	digits := strings.ReplaceAll(mantissa, ".", "")
	asDouble := strconv.FormatFloat(float64(m), 'e', -1, 64)
	exact, exactExponent, _ := strings.Cut(asDouble, "e")
	exact = strings.ReplaceAll(exact, ".", "")
	if len(exact) != len(digits)+1 || exact[len(exact)-1] != '5' || exactExponent != exponent {
		return shortest
	}
	if decimal, ok := new(big.Rat).SetString(asDouble); !ok || decimal.Cmp(new(big.Rat).SetFloat64(float64(m))) != 0 {
		return shortest
	}
	below, _ := strconv.ParseUint(exact[:len(digits)], 10, 64)
	var even uint64
	switch {
	case below%2 == 0:
		even = below
	default:
		even = below + 1
	}
	text := strconv.FormatUint(even, 10)
	if len(text) != len(digits) {
		return shortest
	}
	candidate := text[:1]
	if len(text) > 1 {
		candidate += "." + text[1:]
	}
	candidate += "e" + exponent
	if f, err := strconv.ParseFloat(candidate, 32); err != nil || float32(f) != m {
		return shortest
	}
	return candidate
}

// subnormalNumber is a subnormal number: significand times 2 to the minus
// unitExponent, halved. So the number is 2*significand units, and the
// decimals that round to it lie between 2*significand-1 and 2*significand+1
// units.
type subnormalNumber struct {
	significand  uint64
	unitExponent uint
}

// formatNumberText writes a number in the text form described at the top
// of this file, from its shortest form in Go's d.ddde±XX notation.
func formatNumberText(nan, infinite, negative, zero bool, shortest string, plain bool, sub *subnormalNumber) string {
	if nan {
		return "NaN"
	}
	sign := ""
	if negative {
		sign = "-"
	}
	if infinite {
		return sign + "Infinity"
	}
	if zero {
		return sign + "0.0"
	}

	mantissa, exponentText, _ := strings.Cut(shortest, "e")
	digits := strings.ReplaceAll(mantissa, ".", "")
	exponent, _ := strconv.Atoi(exponentText)
	if len(digits) == 1 && sub != nil {
		if twoDigits, at, ok := closestTwoDigits(sub, exponent); ok {
			digits, exponent = twoDigits, at
		}
	}

	first, rest := digits[:1], digits[1:]
	if !plain {
		if rest == "" {
			rest = "0"
		}
		return sign + first + "." + rest + "E" + strconv.Itoa(exponent)
	}
	if exponent >= 0 {
		whole := exponent + 1
		if len(digits) <= whole {
			return sign + digits + strings.Repeat("0", whole-len(digits)) + ".0"
		}
		return sign + digits[:whole] + "." + digits[whole:]
	}
	return sign + "0." + strings.Repeat("0", -exponent-1) + digits
}

// closestTwoDigits returns the two-digit decimal written for a subnormal
// number whose shortest form has a single digit, at exponent: the two-digit
// decimal closest to the number, if it still rounds to the number and is not
// that single digit itself. Ties go to the even digit. It returns the
// decimal's digits and exponent.
func closestTwoDigits(number *subnormalNumber, exponent int) (string, int, bool) {
	ten := func(power int) *big.Int {
		if power < 0 {
			power = -power
		}
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(power)), nil)
	}
	unit := new(big.Int).Lsh(big.NewInt(1), number.unitExponent)
	x := new(big.Int).SetUint64(2 * number.significand)

	// The decade of the number: 10^decade <= x < 10^(decade+1). The single
	// digit may have rounded up into the next decade.
	decade := exponent - 1
	if new(big.Int).Mul(x, ten(exponent)).Cmp(unit) >= 0 {
		decade = exponent
	}

	// The two-digit decimals c*10^(decade-1) either side of the number,
	// compared with it as c*unit against units*10^(1-decade)
	scale := ten(decade - 1)
	below := new(big.Int).Div(new(big.Int).Mul(x, scale), unit)
	above := new(big.Int).Add(below, big.NewInt(1))
	even := number.significand%2 == 0
	low := new(big.Int).Mul(new(big.Int).Sub(x, big.NewInt(1)), scale)
	high := new(big.Int).Mul(new(big.Int).Add(x, big.NewInt(1)), scale)
	roundsToNumber := func(c *big.Int) bool {
		d := new(big.Int).Mul(c, unit)
		if even {
			return d.Cmp(low) >= 0 && d.Cmp(high) <= 0
		}
		return d.Cmp(low) > 0 && d.Cmp(high) < 0
	}

	var chosen *big.Int
	belowOK, aboveOK := roundsToNumber(below), roundsToNumber(above)
	switch {
	case belowOK && aboveOK:
		scaled := new(big.Int).Mul(x, scale)
		fromBelow := new(big.Int).Sub(scaled, new(big.Int).Mul(below, unit))
		toAbove := new(big.Int).Sub(new(big.Int).Mul(above, unit), scaled)
		switch fromBelow.Cmp(toAbove) {
		case -1:
			chosen = below
		case 1:
			chosen = above
		default:
			if below.Bit(0) == 0 {
				chosen = below
			} else {
				chosen = above
			}
		}
	case belowOK:
		chosen = below
	case aboveOK:
		chosen = above
	default:
		return "", 0, false
	}

	// A multiple of ten is a single digit, which the shortest form already is
	if new(big.Int).Mod(chosen, big.NewInt(10)).Sign() == 0 {
		return "", 0, false
	}
	return chosen.String(), decade, true
}

// saturatingInt32 converts a float64 (or a float32's value) to an int32,
// saturating: NaN is 0, a value beyond the int range is the nearest end of
// it, and anything else is truncated toward zero. Go's own
// conversion of an out-of-range value is implementation-defined, and
// differs.
func saturatingInt32(d float64) int32 {
	switch {
	case d != d:
		return 0
	case d >= math.MaxInt32:
		return math.MaxInt32
	case d <= math.MinInt32:
		return math.MinInt32
	}
	return int32(d)
}

// saturatingInt64 converts a float64 to an int64 as saturatingInt32
// converts one to an int32.
func saturatingInt64(d float64) int64 {
	switch {
	case d != d:
		return 0
	case d >= 0x1p63:
		return math.MaxInt64
	case d <= -0x1p63:
		return math.MinInt64
	}
	return int64(d)
}
