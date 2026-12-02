package kinetica

// What a JSON BulkInserter takes for a valid JSON record, and joining
// records into one JSON array.
//
// A record is valid when the lenient parse of org.json (its 20260814
// release, not in strict mode) reads it as an object. That parse takes
// unquoted and single-quoted names and values, ";" between members, trailing
// and empty commas, and ignores whatever follows the object, but not a name
// twice in one object. This reproduces that parse, answering only whether it
// succeeds.
//
// This parse keeps its own stack, so it has no limit on nesting depth.

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
)

// IsValidJSON reports whether text is a JSON object as a lenient parse
// reads one. That parse takes unquoted and single-quoted names and values,
// ";" between members, trailing and empty commas, and ignores whatever
// follows the object, so that {a:1} and {"a":[1,]} x are valid; but not a
// name twice in one object. A JSON BulkInserter with ValidateJSON refuses a
// record this finds invalid.
func IsValidJSON(text string) bool { return isValidLenientJSON(text, true) }

// IsValidJSONArray reports whether text is a JSON array, parsed as
// leniently as IsValidJSON parses an object, so that [1,,2] and ['a'] are
// valid.
func IsValidJSONArray(text string) bool { return isValidLenientJSON(text, false) }

// isValidLenientJSON reports whether text parses as an object (object) or
// an array, as the lenient JSON library parses them.
func isValidLenientJSON(text string, object bool) bool {
	x := &lenientJSONScanner{chars: []rune(text)}
	open, stack, step := '{', []jsonFrame{{object: true, names: map[string]struct{}{}}}, jsonStepName
	if !object {
		open, stack, step = '[', []jsonFrame{{}}, jsonStepFirstElement
	}
	if x.nextNonSpace() != open {
		return false
	}
	for {
		switch step {
		case jsonStepName:
			c := x.nextNonSpace()
			if c == 0 {
				return false
			}
			if c == '}' {
				step = jsonStepClose
				break
			}
			name, ok := x.readSimpleValue(c)
			if !ok || x.nextNonSpace() != ':' {
				return false
			}
			top := &stack[len(stack)-1]
			if !top.object {
				return false
			}
			key := utf16Key(name)
			if _, duplicate := top.names[key]; duplicate {
				return false
			}
			top.names[key] = struct{}{}
			step = jsonStepValue

		case jsonStepValue:
			switch c := x.nextNonSpace(); c {
			case '[':
				if !x.back() {
					return false
				}
				x.nextNonSpace()
				stack = append(stack, jsonFrame{})
				step = jsonStepFirstElement
			case '{':
				if !x.back() {
					return false
				}
				x.nextNonSpace()
				stack = append(stack, jsonFrame{object: true, names: map[string]struct{}{}})
				step = jsonStepName
			default:
				if _, ok := x.readSimpleValue(c); !ok {
					return false
				}
				step = jsonStepAfterValue
			}

		case jsonStepFirstElement:
			switch x.nextNonSpace() {
			case 0:
				return false
			case ']':
				step = jsonStepClose
			default:
				if !x.back() {
					return false
				}
				step = jsonStepElement
			}

		case jsonStepElement:
			// A comma where an element would be leaves the element out
			comma := x.nextNonSpace() == ','
			if !x.back() {
				return false
			}
			if comma {
				step = jsonStepAfterValue
			} else {
				step = jsonStepValue
			}

		case jsonStepAfterValue:
			if stack[len(stack)-1].object {
				switch x.nextNonSpace() {
				case ',':
					c := x.nextNonSpace()
					switch {
					case c == '}':
						step = jsonStepClose
					case x.end():
						return false
					default:
						if !x.back() {
							return false
						}
						step = jsonStepName
					}
				case ';':
					step = jsonStepName
				case '}':
					step = jsonStepClose
				default:
					return false
				}
			} else {
				switch x.nextNonSpace() {
				case ',':
					switch x.nextNonSpace() {
					case 0:
						return false
					case ']':
						step = jsonStepClose
					default:
						if !x.back() {
							return false
						}
						step = jsonStepElement
					}
				case ']':
					step = jsonStepClose
				default:
					return false
				}
			}

		case jsonStepClose:
			// Whatever follows the outermost object is not read
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return true
			}
			step = jsonStepAfterValue
		}
	}
}

// toJSONArray joins the records, each already JSON, into one JSON array.
func toJSONArray(records []string) string {
	return "[" + strings.Join(records, ",") + "]"
}

// jsonStep is what the parse expects next: the steps of the lenient JSON
// library's object, array and value reading.
type jsonStep int

const (
	// jsonStepName: a member's name, or the end of the object.
	jsonStepName jsonStep = iota
	// jsonStepValue: a value.
	jsonStepValue
	// jsonStepFirstElement: the first element of an array, or its end.
	jsonStepFirstElement
	// jsonStepElement: an element of an array, which may be left out.
	jsonStepElement
	// jsonStepAfterValue: what follows a member or an element.
	jsonStepAfterValue
	// jsonStepClose: the end of the innermost object or array.
	jsonStepClose
)

// jsonFrame is an object or array being parsed; an object with the names it
// has, as keys of UTF-16 units (see utf16Key).
type jsonFrame struct {
	object bool
	names  map[string]struct{}
}

// utf16Key makes a map key of UTF-16 units, two bytes per unit, so that
// names compare by their UTF-16 units, lone surrogates included.
func utf16Key(units []uint16) string {
	b := make([]byte, 0, 2*len(units))
	for _, u := range units {
		b = append(b, byte(u>>8), byte(u))
	}
	return string(b)
}

// lenientJSONScanner reads the text's characters as the lenient JSON
// library's tokenizer does.
type lenientJSONScanner struct {
	chars       []rune
	pos         int
	eof         bool
	index       int64
	previous    rune
	usePrevious bool
}

// next is the next character, or 0 at the end. A NUL in the text reads as
// the end too, and reading goes on after it; the index and the previous
// character are not updated for a NUL.
func (x *lenientJSONScanner) next() rune {
	var c rune
	if x.usePrevious {
		x.usePrevious = false
		c = x.previous
	} else if x.pos < len(x.chars) {
		c = x.chars[x.pos]
		x.pos++
	}
	if c == 0 {
		x.eof = true
		return 0
	}
	x.index++
	x.previous = c
	return c
}

// back steps back one character, reporting whether it could.
func (x *lenientJSONScanner) back() bool {
	if x.usePrevious || x.index == 0 {
		return false
	}
	x.index--
	x.usePrevious = true
	x.eof = false
	return true
}

// end reports whether the text has been read to its end.
func (x *lenientJSONScanner) end() bool { return x.eof && !x.usePrevious }

// nextNonSpace is the next character above a space.
func (x *lenientJSONScanner) nextNonSpace() rune {
	for {
		c := x.next()
		if c == 0 || c > ' ' {
			return c
		}
	}
}

// readQuoted reads the rest of a string quoted with quote, as UTF-16
// units.
func (x *lenientJSONScanner) readQuoted(quote rune) ([]uint16, bool) {
	var units []uint16
	for {
		c := x.next()
		switch {
		case c == 0 || c == '\n' || c == '\r':
			return nil, false
		case c == '\\':
			switch escaped := x.next(); escaped {
			case '"', '\'', '/', '\\':
				units = utf16.AppendRune(units, escaped)
			case 'b':
				units = append(units, '\b')
			case 'f':
				units = append(units, '\f')
			case 'n':
				units = append(units, '\n')
			case 'r':
				units = append(units, '\r')
			case 't':
				units = append(units, '\t')
			case 'u':
				hex, ok := x.nextChars(4)
				if !ok {
					return nil, false
				}
				v, ok := parseHexInt(hex)
				if !ok {
					return nil, false
				}
				// One unit, possibly a lone surrogate: the value's low 16 bits
				units = append(units, uint16(v))
			default:
				return nil, false
			}
		case c == quote:
			return units, true
		default:
			units = utf16.AppendRune(units, c)
		}
	}
}

// nextChars is the next n characters.
func (x *lenientJSONScanner) nextChars(n int) (string, bool) {
	chars := make([]rune, 0, n)
	for i := 0; i < n; i++ {
		chars = append(chars, x.next())
		if x.end() {
			return "", false
		}
	}
	return string(chars), true
}

// readSimpleValue reads a string or an unquoted value, starting at first,
// returned as the UTF-16 units of what unquotedValueText makes of it.
func (x *lenientJSONScanner) readSimpleValue(first rune) ([]uint16, bool) {
	if first == '"' || first == '\'' {
		return x.readQuoted(first)
	}
	var run []rune
	c := first
	for c >= ' ' && !strings.ContainsRune(",:]}/\\\"[{;=#", c) {
		run = append(run, c)
		c = x.next()
	}
	if !x.eof && !x.back() {
		return nil, false
	}
	s := strings.TrimFunc(string(run), func(r rune) bool { return r <= ' ' })
	if s == "" {
		return nil, false
	}
	return utf16.Encode([]rune(unquotedValueText(s))), true
}

// parseHexInt reads s as a base-16 integer, as the \u escape reads its
// four characters: an optional sign, then hex digits.
func parseHexInt(s string) (uint32, bool) {
	negative := false
	digits := s
	if strings.HasPrefix(digits, "-") {
		negative, digits = true, digits[1:]
	} else {
		digits = strings.TrimPrefix(digits, "+")
	}
	if digits == "" {
		return 0, false
	}
	for _, r := range digits {
		if !isHexDigit(r) {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(digits, 16, 64)
	if err != nil {
		return 0, false
	}
	if negative {
		v = -v
	}
	return uint32(v), true
}

func isHexDigit(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// unquotedValueText is the text of what the lenient JSON library makes of
// an unquoted value: true, false and null in any case, a number in
// its canonical form, or else the text itself.
func unquotedValueText(s string) string {
	for _, word := range []string{"true", "false", "null"} {
		if equalFoldSimple(s, word) {
			return word
		}
	}
	startsNumber := s != "" && ((s[0] >= '0' && s[0] <= '9') || s[0] == '-')
	if startsNumber && utf16Len(s) <= 1000 {
		if number, ok := unquotedNumberText(s); ok {
			return number
		}
	}
	return s
}

// unquotedNumberText is the text of the number the lenient JSON library
// reads: a decimal as scaledDecimal.String writes it (or, failing that, as
// formatDouble writes a double), or an integer as it is.
func unquotedNumberText(s string) (string, bool) {
	if strings.ContainsAny(s, ".eE") || s == "-0" {
		if d, ok := parseScaledDecimal(s); ok {
			if strings.HasPrefix(s, "-") && d.digits == "0" {
				return "-0.0", true
			}
			return d.String(), true
		}
		if v, ok := parseDoubleText(s); ok && !math.IsInf(v, 0) && !math.IsNaN(v) {
			return formatDouble(v), true
		}
		return "", false
	}
	// A leading zero followed by a digit is not a number
	if len(s) >= 2 && s[0] == '0' && s[1] >= '0' && s[1] <= '9' {
		return "", false
	}
	if len(s) >= 3 && s[0] == '-' && s[1] == '0' && s[2] >= '0' && s[2] <= '9' {
		return "", false
	}
	if isASCIIDigits(strings.TrimPrefix(s, "-")) {
		return s, true
	}
	return "", false
}

// scaledDecimal is a decimal held as an unscaled value (its digits and
// sign) and a scale: its value is the unscaled value times ten to the power
// of minus the scale.
type scaledDecimal struct {
	negative bool
	digits   string
	scale    int32
}

// parseScaledDecimal reads s as a decimal, for the ASCII forms the lenient
// JSON library passes it: an optional sign, digits with an optional point,
// and an optional exponent. The scale is the number of digits after the
// point less the exponent, and must fit in 32 bits.
func parseScaledDecimal(s string) (scaledDecimal, bool) {
	if s == "" {
		return scaledDecimal{}, false
	}
	negative := false
	rest := s
	switch s[0] {
	case '-':
		negative, rest = true, s[1:]
	case '+':
		rest = s[1:]
	}
	significand, exponentText, hasExponent := rest, "", false
	if i := strings.IndexAny(rest, "eE"); i >= 0 {
		significand, exponentText, hasExponent = rest[:i], rest[i+1:], true
	}
	whole, fraction, _ := strings.Cut(significand, ".")
	if whole == "" && fraction == "" {
		return scaledDecimal{}, false
	}
	if !isASCIIDigits(whole + fraction) {
		return scaledDecimal{}, false
	}
	var exponent int64
	if hasExponent {
		e, ok := parseScaledDecimalExponent(exponentText)
		if !ok {
			return scaledDecimal{}, false
		}
		exponent = e
	}
	scale := int64(len(fraction)) - exponent
	if scale < math.MinInt32 || scale > math.MaxInt32 {
		return scaledDecimal{}, false
	}
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		digits = "0"
	}
	return scaledDecimal{negative: negative, digits: digits, scale: int32(scale)}, true
}

// parseScaledDecimalExponent reads the decimal's exponent: a sign, then
// digits, no more than 10 of them after leading zeros.
func parseScaledDecimalExponent(t string) (int64, bool) {
	if t == "" {
		return 0, false
	}
	negative := false
	digits := t
	switch t[0] {
	case '-':
		negative, digits = true, t[1:]
	case '+':
		digits = t[1:]
	}
	if !isASCIIDigits(digits) {
		return 0, false
	}
	significant := digits
	if len(digits) > 10 {
		significant = strings.TrimLeft(digits, "0")
	}
	if len(significant) > 10 {
		return 0, false
	}
	var v int64
	if significant != "" {
		v, _ = strconv.ParseInt(significant, 10, 64)
	}
	if negative {
		v = -v
	}
	return v, true
}

// String writes the decimal plainly, or with an E exponent for a negative
// scale or an exponent below -6.
func (d scaledDecimal) String() string {
	var b strings.Builder
	if d.negative && d.digits != "0" {
		b.WriteByte('-')
	}
	digits := d.digits
	if d.scale == 0 {
		b.WriteString(digits)
		return b.String()
	}
	adjusted := -int64(d.scale) + int64(len(digits)-1)
	if d.scale > 0 && adjusted >= -6 {
		scale := int(d.scale)
		if len(digits) > scale {
			b.WriteString(digits[:len(digits)-scale] + "." + digits[len(digits)-scale:])
		} else {
			b.WriteString("0." + strings.Repeat("0", scale-len(digits)) + digits)
		}
		return b.String()
	}
	b.WriteString(digits[:1])
	if len(digits) > 1 {
		b.WriteString("." + digits[1:])
	}
	if adjusted != 0 {
		b.WriteByte('E')
		if adjusted > 0 {
			b.WriteByte('+')
		}
		b.WriteString(strconv.FormatInt(adjusted, 10))
	}
	return b.String()
}

// parseDoubleText reads s as a double, for the ASCII forms the lenient JSON
// library passes it: an optional sign, a decimal or a hexadecimal floating
// point number, and an optional type suffix (f, F, d or D).
func parseDoubleText(s string) (float64, bool) {
	return parseFloatingText(s, 64)
}

// parseFloating reads s as a double (bitSize 64) or a float (bitSize 32):
// the text with any characters up to a space trimmed, then an optional sign
// and NaN or Infinity, or a number parseFloatingText reads, rounded to the
// size once.
func parseFloating(s string, bitSize int) (float64, bool) {
	t := strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
	unsigned := strings.TrimLeft(t, "+-")
	if len(t)-len(unsigned) <= 1 {
		switch unsigned {
		case "NaN":
			return math.NaN(), true
		case "Infinity":
			if strings.HasPrefix(t, "-") {
				return math.Inf(-1), true
			}
			return math.Inf(1), true
		}
	}
	return parseFloatingText(t, bitSize)
}

// parseFloatingText is parseDoubleText, rounding to bitSize bits.
func parseFloatingText(s string, bitSize int) (float64, bool) {
	t := s
	if n := len(t); n > 0 && strings.ContainsRune("fFdD", rune(t[n-1])) {
		t = t[:n-1]
	}
	if t == "" {
		return 0, false
	}
	negative := false
	rest := t
	switch t[0] {
	case '-':
		negative, rest = true, t[1:]
	case '+':
		rest = t[1:]
	}
	var v float64
	var ok bool
	if strings.HasPrefix(rest, "0x") || strings.HasPrefix(rest, "0X") {
		v, ok = parseHexFloat(rest[2:], bitSize)
	} else {
		v, ok = parseDecimalFloat(rest, bitSize)
	}
	if !ok {
		return 0, false
	}
	if negative {
		v = -v
	}
	return v, true
}

// isSignedDigits reports whether e is an optional sign followed by digits.
func isSignedDigits(e string) bool {
	if strings.HasPrefix(e, "+") || strings.HasPrefix(e, "-") {
		e = e[1:]
	}
	return isASCIIDigits(e)
}

// parseDecimalFloat reads a decimal floating point number. Overflow is
// infinity and underflow zero.
func parseDecimalFloat(t string, bitSize int) (float64, bool) {
	significand, exponent, hasExponent := t, "", false
	if i := strings.IndexAny(t, "eE"); i >= 0 {
		significand, exponent, hasExponent = t[:i], t[i+1:], true
	}
	whole, fraction, _ := strings.Cut(significand, ".")
	if whole == "" && fraction == "" {
		return 0, false
	}
	if !isASCIIDigits(whole + fraction) {
		return 0, false
	}
	if hasExponent && !isSignedDigits(exponent) {
		return 0, false
	}
	if whole == "" {
		whole = "0"
	}
	if fraction == "" {
		fraction = "0"
	}
	if !hasExponent {
		exponent = "0"
	}
	v, err := strconv.ParseFloat(whole+"."+fraction+"e"+exponent, bitSize)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return v, true
}

// parseHexFloat reads a hexadecimal floating point number after its 0x: hex
// digits only (Go's parser would also take underscores) and a binary
// exponent, which is required.
func parseHexFloat(t string, bitSize int) (float64, bool) {
	i := strings.IndexAny(t, "pP")
	if i < 0 {
		return 0, false
	}
	significand, exponent := t[:i], t[i+1:]
	whole, fraction, _ := strings.Cut(significand, ".")
	if whole == "" && fraction == "" {
		return 0, false
	}
	for _, r := range whole + fraction {
		if !isHexDigit(r) {
			return 0, false
		}
	}
	if !isSignedDigits(exponent) {
		return 0, false
	}
	v, err := strconv.ParseFloat("0x"+whole+"."+fraction+"p"+exponent, bitSize)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return v, true
}
