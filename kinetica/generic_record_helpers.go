package kinetica

// The value helpers of a GenericRecord: vectors, arrays, JSON and decimals
// put into and read from a record's columns in the forms the columns hold
// them.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// columnAt returns the column at index, failing as Go's index check does.
func (r *GenericRecord) columnAt(index int) (*Column, error) {
	if index < 0 || index >= len(r.values) {
		return nil, NewError(KindConfig, fmt.Sprintf("index out of range [%d] with length %d", index, len(r.values)))
	}
	return r.recordType.columns[index], nil
}

// indexOf returns the index of the named column, failing with a message
// that the field does not exist for a name with no column.
func (r *GenericRecord) indexOf(name string) (int, error) {
	index := r.recordType.ColumnIndex(name)
	if index < 0 {
		return -1, NewError(KindConfig, "Field '"+name+"'' does not exist.")
	}
	return index, nil
}

// ============================================================================
// Vectors
// ============================================================================

// PutVector sets a vector column's value to a vector: a []float32, or its
// JSON text ("[1.5,2,3]", read as Jackson reads an array of floats), stored
// as its floats' little-endian bytes. The vector must have the column's
// dimensions ("Unmatched vector dimensions: found 2 but expected 3"); a
// column that is not a vector fails with "Not a vector column", and a value
// of another type with "Unsupported type for vector: <type>". nil sets the
// value to null.
func (r *GenericRecord) PutVector(index int, value any) error {
	column, err := r.columnAt(index)
	if err != nil {
		return err
	}
	dimensions := column.VectorDimensions()
	if dimensions < 0 {
		return NewError(KindAPI, "Not a vector column")
	}
	var floats []float32
	switch x := value.(type) {
	case nil:
		r.values[index] = Value{}
		return nil
	case string:
		var ok bool
		if floats, ok = readJacksonFloatArray(x); !ok {
			return NewError(KindAPI, "Error reading vector string")
		}
	case []float32:
		floats = x
	default:
		return NewError(KindAPI, fmt.Sprintf("Unsupported type for vector: %T", value))
	}
	if len(floats) != dimensions {
		return NewError(KindAPI, fmt.Sprintf("Unmatched vector dimensions: found %d but expected %d", len(floats), dimensions))
	}
	b := make([]byte, 0, 4*len(floats))
	for _, f := range floats {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
	}
	r.values[index] = BytesValue(b)
	return nil
}

// PutVectorByName sets the named vector column's value, as PutVector does.
func (r *GenericRecord) PutVectorByName(name string, value any) error {
	index, err := r.indexOf(name)
	if err != nil {
		return err
	}
	return r.PutVector(index, value)
}

// GetVector returns a vector column's value as its floats, read
// little-endian from its bytes, as many as the column has dimensions. A
// column that is not a vector fails with "Not a vector column"; a null value
// is nil.
func (r *GenericRecord) GetVector(index int) ([]float32, error) {
	column, err := r.columnAt(index)
	if err != nil {
		return nil, err
	}
	dimensions := column.VectorDimensions()
	if dimensions < 0 {
		return nil, NewError(KindAPI, "Not a vector column")
	}
	v := r.values[index]
	if v.kind == ValueNull {
		return nil, nil
	}
	if v.kind != ValueBytes {
		return nil, NewError(KindAPI, fmt.Sprintf("The value of vector column %s is a %s, not bytes", column.name, v.kind))
	}
	if len(v.b) < 4*dimensions {
		return nil, NewError(KindAPI, fmt.Sprintf("The value of vector column %s has %d bytes, too few for %d dimensions",
			column.name, len(v.b), dimensions))
	}
	floats := make([]float32, dimensions)
	for i := range floats {
		floats[i] = math.Float32frombits(binary.LittleEndian.Uint32(v.b[4*i:]))
	}
	return floats, nil
}

// GetVectorByName returns the named vector column's value, as GetVector
// does.
func (r *GenericRecord) GetVectorByName(name string) ([]float32, error) {
	index, err := r.indexOf(name)
	if err != nil {
		return nil, err
	}
	return r.GetVector(index)
}

// ============================================================================
// Arrays and JSON
// ============================================================================

// PutArray sets a column's value to an array's JSON text: a string as it
// is, nil as null, and any other value written as JSON by
// appendJacksonValue, a float32 or float64 as formatFloat or formatDouble
// writes it: []int32{1, 2, 3} as [1,2,3], []float64{1.5, 2} as [1.5,2.0].
// The column's type is not checked.
func (r *GenericRecord) PutArray(index int, value any) error {
	return r.putJSONText(index, value)
}

// PutArrayByName sets the named column's value, as PutArray does.
func (r *GenericRecord) PutArrayByName(name string, value any) error {
	index, err := r.indexOf(name)
	if err != nil {
		return err
	}
	return r.PutArray(index, value)
}

// PutJSON sets a column's value to a JSON value's text: a string as it is,
// nil as null, and any other value, a map for one, written as PutArray
// writes it, a map's members in order of their names.
func (r *GenericRecord) PutJSON(index int, value any) error {
	return r.putJSONText(index, value)
}

// PutJSONByName sets the named column's value, as PutJSON does.
func (r *GenericRecord) PutJSONByName(name string, value any) error {
	index, err := r.indexOf(name)
	if err != nil {
		return err
	}
	return r.PutJSON(index, value)
}

// putJSONText puts value's JSON text, as Jackson writes it, at index; a nil
// value puts null and a string is put as it is.
func (r *GenericRecord) putJSONText(index int, value any) error {
	if _, err := r.columnAt(index); err != nil {
		return err
	}
	switch x := value.(type) {
	case nil:
		r.values[index] = Value{}
	case string:
		r.values[index] = StringValue(x)
	default:
		text, err := appendJacksonValue(nil, value)
		if err != nil {
			return newErrorWithCause(KindAPI, fmt.Sprintf("Error converting to JSON: %v", value), err)
		}
		r.values[index] = StringValue(string(text))
	}
	return nil
}

// GetArray returns an array column's value read from its JSON text as
// Jackson reads it, an item null where the JSON has null: by the column's
// item type (Column.ArrayType), a []*bool, []*int32, []*int64, []*big.Int
// (ulong), []*float32, []*float64 or []*string; for
// array(bytes), a [][]byte, each item a string's characters as bytes or an
// integer's shortest two's complement bytes, big-endian; and for a vector
// column, GetVector's []float32. Jackson's conversions are kept: a number
// with a fraction is truncated into an integer, a string such as "5" or
// "1.5" read as a number, and "" as null. The text null, or a null value,
// is nil.
func (r *GenericRecord) GetArray(index int) (any, error) {
	column, err := r.columnAt(index)
	if err != nil {
		return nil, err
	}
	if column.IsVector() {
		return r.GetVector(index)
	}
	itemType, isArray, err := column.ArrayType()
	if err != nil {
		return nil, err
	}
	if !isArray {
		return nil, NewError(KindAPI, fmt.Sprintf("Column %s is not an array column", column.name))
	}
	text, isNull, err := r.jsonText(index, column)
	if err != nil || isNull {
		return nil, err
	}
	root, present, _, err := readJacksonTree(text, false)
	if itemType == ColumnTypeBytes && err == nil {
		// Read as Jackson reads a JSON tree: no text is no item
		return jacksonByteArrays(root), nil
	}
	if err != nil || !present {
		return nil, NewError(KindAPI, fmt.Sprintf("Could not read %q as an array", text))
	}
	if root == nil {
		return nil, nil
	}
	items, ok := root.([]any)
	if !ok {
		return nil, NewError(KindAPI, fmt.Sprintf("Could not read %q as an array", text))
	}
	return readJacksonArray(items, itemType)
}

// GetArrayByName returns the named column's array, as GetArray does.
func (r *GenericRecord) GetArrayByName(name string) (any, error) {
	index, err := r.indexOf(name)
	if err != nil {
		return nil, err
	}
	return r.GetArray(index)
}

// GetJSON returns a column's value read from its JSON text as an object, as
// Jackson reads one into a map: an integer as an int32, an int64 or a
// *big.Int, the first that holds it; any other number as a float64;
// strings, booleans and null; arrays as []any and objects as
// map[string]any. The text null, or a null value, is nil.
func (r *GenericRecord) GetJSON(index int) (map[string]any, error) {
	column, err := r.columnAt(index)
	if err != nil {
		return nil, err
	}
	text, isNull, err := r.jsonText(index, column)
	if err != nil || isNull {
		return nil, err
	}
	root, present, _, err := readJacksonTree(text, false)
	if err != nil || !present {
		return nil, NewError(KindAPI, fmt.Sprintf("Could not read %q as a JSON object", text))
	}
	if root == nil {
		return nil, nil
	}
	object, ok := root.(map[string]any)
	if !ok {
		return nil, NewError(KindAPI, fmt.Sprintf("Could not read %q as a JSON object", text))
	}
	return jacksonUntyped(object).(map[string]any), nil
}

// GetJSONByName returns the named column's JSON object, as GetJSON does.
func (r *GenericRecord) GetJSONByName(name string) (map[string]any, error) {
	index, err := r.indexOf(name)
	if err != nil {
		return nil, err
	}
	return r.GetJSON(index)
}

// jsonText returns a column's string value, or that it is null.
func (r *GenericRecord) jsonText(index int, column *Column) (string, bool, error) {
	v := r.values[index]
	switch v.kind {
	case ValueNull:
		return "", true, nil
	case ValueString:
		return v.s, false, nil
	}
	return "", false, NewError(KindAPI, fmt.Sprintf("The value of column %s is a %s, not a string", column.name, v.kind))
}

// jacksonUntyped converts a value readJacksonTree read to the Go values
// Jackson's untyped reading gives (see GetJSON).
func jacksonUntyped(v any) any {
	switch x := v.(type) {
	case json.Number:
		if isIntegralJSON(x) {
			n, _ := new(big.Int).SetString(string(x), 10)
			switch {
			case n.IsInt64() && n.Int64() >= math.MinInt32 && n.Int64() <= math.MaxInt32:
				return int32(n.Int64())
			case n.IsInt64():
				return n.Int64()
			}
			return n
		}
		f, _ := strconv.ParseFloat(string(x), 64)
		return f
	case []any:
		for i := range x {
			x[i] = jacksonUntyped(x[i])
		}
	case map[string]any:
		for key, value := range x {
			x[key] = jacksonUntyped(value)
		}
	}
	return v
}

// jacksonByteArrays reads array(bytes) from the JSON tree: each item a
// string's UTF-16 units, each cast to a byte; an integer (a number with a
// fraction cast to an int64 by saturatingInt64, an integer beyond the int64
// range wrapped to its low 64 bits) as its shortest big-endian two's
// complement; anything else null. A JSON object is read as as many nulls as
// it has members, anything else that is not an array as no item.
func jacksonByteArrays(root any) [][]byte {
	var items []any
	switch x := root.(type) {
	case []any:
		items = x
	case map[string]any:
		items = make([]any, len(x))
	}
	result := make([][]byte, len(items))
	for i, item := range items {
		switch x := item.(type) {
		case string:
			units := utf16Units(x)
			b := make([]byte, len(units))
			for j, u := range units {
				b[j] = byte(u)
			}
			result[i] = b
		case json.Number:
			var value int64
			if isIntegralJSON(x) {
				n, _ := new(big.Int).SetString(string(x), 10)
				low, _ := lowBits(n, 64)
				value = int64(low)
			} else {
				f, _ := strconv.ParseFloat(string(x), 64)
				value = saturatingInt64(f)
			}
			result[i] = shortestTwosComplement(value)
		}
	}
	return result
}

// utf16Units are the UTF-16 units of s.
func utf16Units(s string) []uint16 {
	units := make([]uint16, 0, len(s))
	for _, r := range s {
		if r >= 0x10000 {
			r -= 0x10000
			units = append(units, uint16(0xD800+(r>>10)), uint16(0xDC00+(r&0x3FF)))
		} else {
			units = append(units, uint16(r))
		}
	}
	return units
}

// shortestTwosComplement is the bytes an integer item of array(bytes) is
// read as: 0 as one zero byte, anything else in as few big-endian bytes as
// hold it and its sign.
func shortestTwosComplement(value int64) []byte {
	if value == 0 {
		return []byte{0}
	}
	magnitude := value
	if value < 0 {
		magnitude = ^value
	}
	bits := 64
	for bits > 0 && magnitude>>(bits-1)&1 == 0 {
		bits--
	}
	n := (bits + 8) / 8
	b := make([]byte, n)
	for j := n - 1; j >= 0; j-- {
		b[j] = byte(value)
		value >>= 8
	}
	return b
}

// readJacksonArray converts a JSON array's items to the items of an array
// of itemType, as Jackson converts them into an array of nullable booleans,
// 32-bit, 64-bit or arbitrary-precision integers, floats, doubles or
// strings: a slice of pointers, nil for a null item.
func readJacksonArray(items []any, itemType ColumnType) (any, error) {
	failure := func(i int, item any) error {
		text, _ := json.Marshal(item)
		return NewError(KindAPI, fmt.Sprintf("Could not read item %d (%s) of the array as a %s", i, text,
			strings.ToLower(itemType.String())))
	}
	switch itemType {
	case ColumnTypeBoolean:
		result := make([]*bool, len(items))
		for i, item := range items {
			v, isNull, ok := jacksonBoolean(item)
			if !ok {
				return nil, failure(i, item)
			}
			if !isNull {
				result[i] = &v
			}
		}
		return result, nil
	case ColumnTypeInteger, ColumnTypeLong, ColumnTypeULong:
		bits := map[ColumnType]uint{ColumnTypeInteger: 32, ColumnTypeLong: 64}[itemType]
		ints := make([]*big.Int, len(items))
		for i, item := range items {
			v, ok := jacksonInteger(item, bits)
			if !ok {
				return nil, failure(i, item)
			}
			ints[i] = v
		}
		switch itemType {
		case ColumnTypeInteger:
			result := make([]*int32, len(ints))
			for i, n := range ints {
				if n != nil {
					v := int32(n.Int64())
					result[i] = &v
				}
			}
			return result, nil
		case ColumnTypeLong:
			result := make([]*int64, len(ints))
			for i, n := range ints {
				if n != nil {
					v := n.Int64()
					result[i] = &v
				}
			}
			return result, nil
		}
		return ints, nil
	case ColumnTypeFloat, ColumnTypeDouble:
		bitSize := 32
		if itemType == ColumnTypeDouble {
			bitSize = 64
		}
		floats := make([]*float64, len(items))
		for i, item := range items {
			v, isNull, ok := jacksonFloating(item, bitSize)
			if !ok {
				return nil, failure(i, item)
			}
			if !isNull {
				floats[i] = &v
			}
		}
		if itemType == ColumnTypeDouble {
			return floats, nil
		}
		result := make([]*float32, len(floats))
		for i, f := range floats {
			if f != nil {
				v := float32(*f)
				result[i] = &v
			}
		}
		return result, nil
	}
	// Strings: a number as its text, a boolean as true or false
	result := make([]*string, len(items))
	for i, item := range items {
		var text string
		switch x := item.(type) {
		case nil:
			continue
		case string:
			text = x
		case json.Number:
			text = string(x)
		case bool:
			text = strconv.FormatBool(x)
		default:
			return nil, failure(i, item)
		}
		result[i] = &text
	}
	return result, nil
}

// jacksonBoolean is the boolean Jackson reads from a JSON item: true or
// false; an integer, true when not 0; a string, trimmed, true, True, TRUE,
// false, False or FALSE, or null when empty; null.
func jacksonBoolean(item any) (value, isNull, ok bool) {
	switch x := item.(type) {
	case nil:
		return false, true, true
	case bool:
		return x, false, true
	case json.Number:
		if !isIntegralJSON(x) {
			return false, false, false
		}
		n, _ := new(big.Int).SetString(string(x), 10)
		return n.Sign() != 0, false, true
	case string:
		switch strings.TrimFunc(x, func(r rune) bool { return r <= ' ' }) {
		case "":
			return false, true, true
		case "true", "True", "TRUE":
			return true, false, true
		case "false", "False", "FALSE":
			return false, false, true
		}
	}
	return false, false, false
}

// jacksonInteger is the 32-bit (bits 32), 64-bit (bits 64) or
// arbitrary-precision (bits 0) integer Jackson reads from a JSON item, nil
// for null: an integer in range; a number with a fraction truncated, if in
// range as a double (exactly, for an arbitrary-precision one); a string,
// trimmed, of an integer in range, or null when empty.
func jacksonInteger(item any, bits uint) (*big.Int, bool) {
	inRange := func(n *big.Int) bool {
		if bits == 0 {
			return true
		}
		limit := new(big.Int).Lsh(big.NewInt(1), bits-1)
		return n.Cmp(new(big.Int).Neg(limit)) >= 0 && n.Cmp(limit) < 0
	}
	switch x := item.(type) {
	case nil:
		return nil, true
	case json.Number:
		if isIntegralJSON(x) {
			n, _ := new(big.Int).SetString(string(x), 10)
			return n, inRange(n)
		}
		if bits == 0 {
			r, ok := new(big.Rat).SetString(string(x))
			if !ok {
				return nil, false
			}
			return new(big.Int).Quo(r.Num(), r.Denom()), true
		}
		f, _ := strconv.ParseFloat(string(x), 64)
		if bits == 32 {
			if f < math.MinInt32 || f > math.MaxInt32 {
				return nil, false
			}
			return big.NewInt(int64(saturatingInt32(f))), true
		}
		if f < -0x1p63 || f > 0x1p63 {
			return nil, false
		}
		return big.NewInt(saturatingInt64(f)), true
	case string:
		text := strings.TrimFunc(x, func(r rune) bool { return r <= ' ' })
		if text == "" {
			return nil, true
		}
		sign := ""
		if text[0] == '+' || text[0] == '-' {
			sign, text = text[:1], text[1:]
		}
		if bits == 0 {
			// Jackson reads an arbitrary-precision integer's ASCII digits
			// only
			if !isASCIIDigits(text) {
				return nil, false
			}
		} else {
			// and a 32-bit or a 64-bit one's in any Unicode decimal digits
			// (asciiDigits)
			var ok bool
			if text, ok = asciiDigits(text); !ok {
				return nil, false
			}
		}
		n, ok := new(big.Int).SetString(sign+text, 10)
		return n, ok && inRange(n)
	}
	return nil, false
}

// jacksonFloating is the float (bitSize 32) or double (64) Jackson reads
// from a JSON item: a number rounded to the nearest float or double (an
// integer's sign lost for 0, so -0 is 0); a string: NaN, INF, Infinity,
// +INF, +Infinity, -INF or -Infinity as it is, or else, trimmed, a decimal
// number (jacksonNumberPattern), or null when empty.
func jacksonFloating(item any, bitSize int) (value float64, isNull, ok bool) {
	switch x := item.(type) {
	case nil:
		return 0, true, true
	case json.Number:
		f, _ := strconv.ParseFloat(string(x), bitSize)
		if f == 0 && isIntegralJSON(x) {
			f = 0
		}
		return f, false, true
	case string:
		switch x {
		case "NaN":
			return math.NaN(), false, true
		case "INF", "Infinity", "+INF", "+Infinity":
			return math.Inf(1), false, true
		case "-INF", "-Infinity":
			return math.Inf(-1), false, true
		}
		text := strings.TrimFunc(x, func(r rune) bool { return r <= ' ' })
		if text == "" {
			return 0, true, true
		}
		if !jacksonNumberPattern.MatchString(text) {
			return 0, false, false
		}
		f, ok := parseFloating(text, bitSize)
		return f, false, ok
	}
	return 0, false, false
}

// jacksonNumberPattern is the text Jackson takes for a number from a
// string.
var jacksonNumberPattern = regexp.MustCompile(`^(?:[+-]?[0-9]*\.?[0-9]+(?:[eE][+-]?[0-9]+)?|[+-]?[0-9]+\.)$`)

// readJacksonFloatArray reads JSON text as Jackson reads an array of floats:
// an array, each item a number, or a string a float could be read from, or
// null, which is 0.
func readJacksonFloatArray(text string) ([]float32, bool) {
	root, present, _, err := readJacksonTree(text, false)
	if err != nil || !present {
		return nil, false
	}
	items, ok := root.([]any)
	if !ok {
		return nil, false
	}
	floats := make([]float32, len(items))
	for i, item := range items {
		f, _, ok := jacksonFloating(item, 32)
		if !ok {
			return nil, false
		}
		floats[i] = float32(f)
	}
	return floats, true
}

// ============================================================================
// Decimals
// ============================================================================

// PutDecimal sets a column's value to a number at the column's decimal scale
// (0 for a column that is not a decimal): a float64 by its text as
// formatDouble writes it, a float32 widened to a float64 first, an integer
// or a *big.Int as it is, a json.Number by its text, set to the scale
// without rounding: a number with more digits fails with "Rounding
// necessary". At a scale above 0 the zeros ending the text are left out: 1.5
// at scale 4 is "1.5", 100 is "100.". At scale 0 nothing is left out: 100 is
// "100". A string is set as it is, and nil as null.
func (r *GenericRecord) PutDecimal(index int, value any) error {
	column, err := r.columnAt(index)
	if err != nil {
		return err
	}
	switch x := value.(type) {
	case nil:
		r.values[index] = Value{}
		return nil
	case string:
		r.values[index] = StringValue(x)
		return nil
	case json.Number:
		return r.putDecimalText(index, column, string(x))
	case *big.Int:
		if x == nil {
			r.values[index] = Value{}
			return nil
		}
		return r.putDecimalText(index, column, x.String())
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return r.putDecimalText(index, column, strconv.FormatInt(rv.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return r.putDecimalText(index, column, strconv.FormatUint(rv.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if f != f || math.IsInf(f, 0) {
			text := strings.TrimPrefix(formatDouble(f), "-")
			return NewError(KindConfig, fmt.Sprintf(
				`Character %c is neither a decimal digit number, decimal point, nor "e" notation exponential mark.`, text[0]))
		}
		return r.putDecimalText(index, column, formatDouble(f))
	}
	return NewError(KindConfig, fmt.Sprintf("Unsupported type: %T. Expected float64, float32, an integer, *big.Int, json.Number, or string.", value))
}

// PutDecimalByName sets the named column's value, as PutDecimal does.
func (r *GenericRecord) PutDecimalByName(name string, value any) error {
	index, err := r.indexOf(name)
	if err != nil {
		return err
	}
	return r.PutDecimal(index, value)
}

// putDecimalText sets the value to a number's text at the column's scale.
func (r *GenericRecord) putDecimalText(index int, column *Column, text string) error {
	decimal, ok := parseDecimalText(text)
	if !ok {
		return NewError(KindConfig, fmt.Sprintf("Character array is missing \"exponent\" mark 'e' or 'E': %s", text))
	}
	scaled, ok := decimal.rescaledExactly(int64(column.scale))
	if !ok {
		return NewError(KindConfig, "Rounding necessary")
	}
	plain := scaled.plainString()
	if column.scale > 0 {
		plain = strings.TrimRight(plain, "0")
	}
	r.values[index] = StringValue(plain)
	return nil
}
