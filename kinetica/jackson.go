package kinetica

// JSON as the Jackson library writes and reads it.
//
// Written: encoding/json cannot write it, as it always escapes U+2028 and
// U+2029, and writes control characters with lower-case hex digits.
//
// Read: Jackson reads the first JSON value of a text as a tree, with the
// limits of its default read constraints, which encoding/json does not have,
// and takes any number, where encoding/json refuses one beyond a float64.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// jacksonHexDigits are the digits Jackson writes a \u escape with.
const jacksonHexDigits = "0123456789ABCDEF"

// appendJacksonString appends s to b as a JSON string, as Jackson writes
// one: a quote and a backslash escaped, backspace, form feed, newline,
// carriage return and tab in their short forms, every other control
// character as \u00XX in upper case, and everything else as it is.
func appendJacksonString(b []byte, s string) []byte {
	b = append(b, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		b = append(b, s[start:i]...)
		switch c {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\b':
			b = append(b, '\\', 'b')
		case '\f':
			b = append(b, '\\', 'f')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		default:
			b = append(b, '\\', 'u', '0', '0', jacksonHexDigits[c>>4], jacksonHexDigits[c&0xF])
		}
		start = i + 1
	}
	b = append(b, s[start:]...)
	return append(b, '"')
}

// appendJacksonValue appends v as JSON, as Jackson writes the value it
// stands for: null; a boolean; an integer; a float32 or float64 as
// formatFloat or formatDouble writes it, a NaN or an infinity quoted; a
// string escaped as Jackson escapes one; a []byte as its base64 text,
// quoted; a *big.Int or a json.Number as its digits; a slice or array as an
// array; a map as an object, its keys in order of their text; through
// pointers and interfaces. Any other value, a struct for one, is written by
// encoding/json. A value none of these can write fails.
func appendJacksonValue(b []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return append(b, "null"...), nil
	case json.Number:
		return append(b, x...), nil
	case *big.Int:
		if x == nil {
			return append(b, "null"...), nil
		}
		return x.Append(b, 10), nil
	case []byte:
		if x == nil {
			return append(b, "null"...), nil
		}
		b = append(b, '"')
		b = base64.StdEncoding.AppendEncode(b, x)
		return append(b, '"'), nil
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return append(b, "null"...), nil
		}
		return appendJacksonValue(b, rv.Elem().Interface())
	case reflect.Bool:
		return strconv.AppendBool(b, rv.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.AppendInt(b, rv.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.AppendUint(b, rv.Uint(), 10), nil
	case reflect.Float32:
		f := float32(rv.Float())
		if f != f || math.IsInf(float64(f), 0) {
			return appendJacksonString(b, formatFloat(f)), nil
		}
		return append(b, formatFloat(f)...), nil
	case reflect.Float64:
		f := rv.Float()
		if f != f || math.IsInf(f, 0) {
			return appendJacksonString(b, formatDouble(f)), nil
		}
		return append(b, formatDouble(f)...), nil
	case reflect.String:
		return appendJacksonString(b, rv.String()), nil
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return append(b, "null"...), nil
		}
		if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
			return appendJacksonValue(b, rv.Bytes())
		}
		b = append(b, '[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				b = append(b, ',')
			}
			var err error
			if b, err = appendJacksonValue(b, rv.Index(i).Interface()); err != nil {
				return b, err
			}
		}
		return append(b, ']'), nil
	case reflect.Map:
		if rv.IsNil() {
			return append(b, "null"...), nil
		}
		type member struct {
			name  string
			value any
		}
		members := make([]member, 0, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			members = append(members, member{fmt.Sprint(it.Key().Interface()), it.Value().Interface()})
		}
		sort.Slice(members, func(i, j int) bool { return members[i].name < members[j].name })
		b = append(b, '{')
		for i, m := range members {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendJacksonString(b, m.name)
			b = append(b, ':')
			var err error
			if b, err = appendJacksonValue(b, m.value); err != nil {
				return b, err
			}
		}
		return append(b, '}'), nil
	}
	text, err := json.Marshal(v)
	if err != nil {
		return b, err
	}
	return append(b, text...), nil
}

// Jackson's default read constraints (Jackson 2.22), with which this package
// reads type schemas, JSON answers and Avro schemas.
const (
	// jacksonMaxNestingDepth is the deepest an array or object may be, the
	// outermost being at depth 1.
	jacksonMaxNestingDepth = 1000
	// jacksonMaxNumberLength is the most digits a number may have.
	jacksonMaxNumberLength = 1000
	// jacksonMaxNameLength is the longest an object member's name may be: in
	// UTF-16 units read from a text, in bytes of UTF-8 read from bytes, as
	// Jackson reads an answer.
	jacksonMaxNameLength = 50000
	// jacksonMaxStringLength is the longest a string may be, in UTF-16 units.
	jacksonMaxStringLength = 20000000
)

// errJacksonRead is the failure to read a text as Jackson reads it.
var errJacksonRead = errors.New("not JSON Jackson reads")

// readJacksonTree reads the first JSON value of text as Jackson reads a
// tree, within Jackson's default read constraints: objects as
// map[string]any (the last of a repeated name winning), arrays as []any,
// numbers as json.Number, whatever their size, and strings, booleans and
// null as encoding/json gives them. Whatever follows the value is not read;
// end is where it starts. A text holding no value at all (a missing node to
// Jackson) gives present false. With allowComments, /* */ and // comments
// count as white space, as they do for the Jackson reader Avro uses, which
// allows comments.
func readJacksonTree(text string, allowComments bool) (root any, present bool, end int, err error) {
	source := text
	if allowComments {
		if source, err = blankJSONComments(text); err != nil {
			return nil, false, 0, err
		}
	}
	decoder := json.NewDecoder(strings.NewReader(source))
	decoder.UseNumber()

	type container struct {
		object  map[string]any
		array   []any
		name    string
		hasName bool
	}
	var stack []*container
	for {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) && len(stack) == 0 {
				return nil, false, len(text), nil
			}
			return nil, false, 0, errJacksonRead
		}
		var value any
		switch t := token.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				if len(stack)+1 > jacksonMaxNestingDepth {
					return nil, false, 0, errJacksonRead
				}
				c := &container{}
				if t == '{' {
					c.object = map[string]any{}
				} else {
					c.array = []any{}
				}
				stack = append(stack, c)
				continue
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if top.object != nil {
				value = top.object
			} else {
				value = top.array
			}
		case string:
			if len(stack) > 0 && stack[len(stack)-1].object != nil && !stack[len(stack)-1].hasName {
				if utf16Len(t) > jacksonMaxNameLength {
					return nil, false, 0, errJacksonRead
				}
				stack[len(stack)-1].name, stack[len(stack)-1].hasName = t, true
				continue
			}
			if len(t) > jacksonMaxStringLength && utf16Len(t) > jacksonMaxStringLength {
				return nil, false, 0, errJacksonRead
			}
			value = t
		case json.Number:
			if !jacksonNumberLengthOK(string(t)) {
				return nil, false, 0, errJacksonRead
			}
			value = t
		default:
			value = t
		}
		if len(stack) == 0 {
			return value, true, int(decoder.InputOffset()), nil
		}
		top := stack[len(stack)-1]
		if top.object != nil {
			top.object[top.name] = value
			top.hasName = false
		} else {
			top.array = append(top.array, value)
		}
	}
}

// jacksonNumberLengthOK reports whether a JSON number is within Jackson's
// limit on its length: the digits of an integer, or the digits before and
// after the point and in the exponent of any other number. Jackson reads a
// number that starts with a 0 another way, which counts a fraction or an
// exponent that is not there as -1.
func jacksonNumberLengthOK(number string) bool {
	s := strings.TrimPrefix(number, "-")
	var fraction, exponent string
	hasFraction, hasExponent := false, false
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		s, exponent, hasExponent = s[:i], strings.TrimLeft(s[i+1:], "+-"), true
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s, fraction, hasFraction = s[:i], s[i+1:], true
	}
	if !hasFraction && !hasExponent {
		return len(s) <= jacksonMaxNumberLength
	}
	fractionLength, exponentLength := len(fraction), len(exponent)
	if s == "0" {
		if !hasFraction {
			fractionLength = -1
		}
		if !hasExponent {
			exponentLength = -1
		}
	}
	return len(s)+fractionLength+exponentLength <= jacksonMaxNumberLength
}

// blankJSONComments returns text with each comment outside a string, /* to
// */ or // to the end of its line, replaced by as many spaces, so that
// offsets in it are offsets in text. A /* with no */ fails, as it does in
// Jackson.
func blankJSONComments(text string) (string, error) {
	if !strings.Contains(text, "/") {
		return text, nil
	}
	b := []byte(text)
	inString := false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case inString:
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			closing := strings.Index(text[i+2:], "*/")
			if closing < 0 {
				return "", errJacksonRead
			}
			end := i + 2 + closing + 2
			for j := i; j < end; j++ {
				b[j] = ' '
			}
			i = end - 1
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			j := i
			for j < len(b) && b[j] != '\n' && b[j] != '\r' {
				b[j] = ' '
				j++
			}
			i = j - 1
		}
	}
	return string(b), nil
}
