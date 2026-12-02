package kinetica

// Records whose type is known only at runtime, and the rows of a dynamic
// (column-wise) response. A record holds one Value per column of its Type.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ValueKind is the kind of value a Value holds.
type ValueKind uint8

const (
	// ValueNull is no value.
	ValueNull ValueKind = iota
	// ValueInt is a 32-bit integer, an int32; also a boolean, int8 or int16
	// column's value.
	ValueInt
	// ValueLong is a 64-bit integer, an int64; also a timestamp column's.
	ValueLong
	// ValueFloat is a 32-bit floating point number, a float32.
	ValueFloat
	// ValueDouble is a 64-bit floating point number, a float64.
	ValueDouble
	// ValueString is a string; also a date, time, datetime, decimal, char,
	// IPv4, UUID, ulong, WKT, JSON or array column's value.
	ValueString
	// ValueBytes is a byte sequence, a []byte; also a vector or WKB column's
	// value.
	ValueBytes
	// ValueBoolean is a Go bool given to ValueOf. No column takes it: put
	// into a GenericRecord or a map record it fails the record, in a boolean
	// column too; a boolean column takes the int 1 or 0 (BoolValue). A bool
	// field of a struct record is its int (BoolValue).
	ValueBoolean
)

var valueKindNames = [...]string{"null", "int", "long", "float", "double", "string", "bytes", "boolean"}

// String returns the kind's Avro type name, or "null".
func (k ValueKind) String() string {
	if int(k) < len(valueKindNames) {
		return valueKindNames[k]
	}
	return "ValueKind(" + strconv.Itoa(int(k)) + ")"
}

// Value is one value of a record: null, or an int, long, float, double,
// string or bytes. The zero Value is null.
type Value struct {
	kind ValueKind
	// i holds an Int or a Long, or a Float's own 32 bits, which keep a
	// signaling NaN's payload; f holds a Double, or a Float widened.
	i int64
	f float64
	s string
	b []byte
}

// NullValue returns the null Value.
func NullValue() Value { return Value{} }

// IntValue returns an Int Value.
func IntValue(v int32) Value { return Value{kind: ValueInt, i: int64(v)} }

// LongValue returns a Long Value.
func LongValue(v int64) Value { return Value{kind: ValueLong, i: v} }

// FloatValue returns a Float Value.
func FloatValue(v float32) Value {
	return Value{kind: ValueFloat, i: int64(math.Float32bits(v)), f: float64(v)}
}

// float32 returns a Float's value, every bit of it.
func (v Value) float32() float32 { return math.Float32frombits(uint32(v.i)) }

// DoubleValue returns a Double Value.
func DoubleValue(v float64) Value { return Value{kind: ValueDouble, f: v} }

// StringValue returns a String Value.
func StringValue(v string) Value { return Value{kind: ValueString, s: v} }

// BytesValue returns a Bytes Value; nil is an empty byte sequence, not null.
func BytesValue(v []byte) Value {
	if v == nil {
		v = []byte{}
	}
	return Value{kind: ValueBytes, b: v}
}

// BoolValue returns an Int Value of 1 for true and 0 for false, a boolean
// column's value.
func BoolValue(v bool) Value {
	if v {
		return IntValue(1)
	}
	return IntValue(0)
}

// ValueOf converts a Go value to a Value, reporting whether it could:
//
//   - nil is null, and a Value is itself;
//   - bool is a Boolean, which a record puts into a boolean column
//     as an Int of 1 or 0 and which fails it in any other;
//   - int32 is an Int, int64 a Long, float32 a Float, float64 a Double,
//     string a String and []byte Bytes;
//   - int, int8, int16, uint8 and uint16 are an Int where the value fits
//     one, else a Long, so that an untyped constant suits an int column;
//   - uint32 is a Long, and so is a uint64 up to math.MaxInt64; a larger
//     uint64 cannot be converted;
//   - a pointer to any of these is null when nil, and the value it points
//     to otherwise.
func ValueOf(v any) (Value, bool) {
	switch x := v.(type) {
	case nil:
		return Value{}, true
	case Value:
		return x, true
	case *Value:
		if x == nil {
			return Value{}, true
		}
		return *x, true
	case bool:
		value := Value{kind: ValueBoolean}
		if x {
			value.i = 1
		}
		return value, true
	case int32:
		return IntValue(x), true
	case int64:
		return LongValue(x), true
	case float32:
		return FloatValue(x), true
	case float64:
		return DoubleValue(x), true
	case string:
		return StringValue(x), true
	case []byte:
		return BytesValue(x), true
	case int:
		return intOrLong(int64(x)), true
	case int8:
		return IntValue(int32(x)), true
	case int16:
		return IntValue(int32(x)), true
	case uint8:
		return IntValue(int32(x)), true
	case uint16:
		return IntValue(int32(x)), true
	case uint32:
		return LongValue(int64(x)), true
	case uint64:
		if x > math.MaxInt64 {
			return Value{}, false
		}
		return LongValue(int64(x)), true
	case *bool:
		return pointedValue(x)
	case *int32:
		return pointedValue(x)
	case *int64:
		return pointedValue(x)
	case *float32:
		return pointedValue(x)
	case *float64:
		return pointedValue(x)
	case *string:
		return pointedValue(x)
	case *[]byte:
		return pointedValue(x)
	case *int:
		return pointedValue(x)
	case *int8:
		return pointedValue(x)
	case *int16:
		return pointedValue(x)
	case *uint8:
		return pointedValue(x)
	case *uint16:
		return pointedValue(x)
	case *uint32:
		return pointedValue(x)
	case *uint64:
		return pointedValue(x)
	}
	return Value{}, false
}

func pointedValue[T any](p *T) (Value, bool) {
	if p == nil {
		return Value{}, true
	}
	return ValueOf(*p)
}

// intOrLong is an Int where v fits one, and a Long otherwise.
func intOrLong(v int64) Value {
	if v >= math.MinInt32 && v <= math.MaxInt32 {
		return IntValue(int32(v))
	}
	return LongValue(v)
}

// Kind returns the kind of the value.
func (v Value) Kind() ValueKind { return v.kind }

// IsNull reports whether the value is null.
func (v Value) IsNull() bool { return v.kind == ValueNull }

// AsInt returns an Int's value.
func (v Value) AsInt() (int32, bool) {
	if v.kind == ValueInt {
		return int32(v.i), true
	}
	return 0, false
}

// AsLong returns a Long's value, or an Int's widened.
func (v Value) AsLong() (int64, bool) {
	if v.kind == ValueInt || v.kind == ValueLong {
		return v.i, true
	}
	return 0, false
}

// AsFloat returns a Float's value.
func (v Value) AsFloat() (float32, bool) {
	if v.kind == ValueFloat {
		return v.float32(), true
	}
	return 0, false
}

// AsDouble returns a Double's value, or a Float's widened.
func (v Value) AsDouble() (float64, bool) {
	if v.kind == ValueFloat || v.kind == ValueDouble {
		return v.f, true
	}
	return 0, false
}

// AsString returns a String's value.
func (v Value) AsString() (string, bool) {
	if v.kind == ValueString {
		return v.s, true
	}
	return "", false
}

// AsBytes returns a Bytes value's bytes, which the caller must not change.
func (v Value) AsBytes() ([]byte, bool) {
	if v.kind == ValueBytes {
		return v.b, true
	}
	return nil, false
}

// AsBool returns a Boolean's value, or whether an Int is not 0, a boolean
// column's value.
func (v Value) AsBool() (bool, bool) {
	if v.kind == ValueInt || v.kind == ValueBoolean {
		return v.i != 0, true
	}
	return false, false
}

// Interface returns the value as a Go value: nil, int32, int64, float32,
// float64, string, []byte or bool.
func (v Value) Interface() any {
	switch v.kind {
	case ValueInt:
		return int32(v.i)
	case ValueLong:
		return v.i
	case ValueFloat:
		return v.float32()
	case ValueDouble:
		return v.f
	case ValueString:
		return v.s
	case ValueBytes:
		return v.b
	case ValueBoolean:
		return v.i != 0
	}
	return nil
}

// String returns the value's text: "null", an Int or a Long in decimal, a
// Float or a Double as formatFloat and formatDouble write it (1.0, 1.0E7,
// NaN, Infinity), a string as it is, bytes as Go prints a []byte ("[1 2]")
// and a Boolean as true or false. A record's String writes its values as
// Avro does instead.
func (v Value) String() string {
	switch v.kind {
	case ValueInt, ValueLong:
		return strconv.FormatInt(v.i, 10)
	case ValueFloat:
		return formatFloat(v.float32())
	case ValueDouble:
		return formatDouble(v.f)
	case ValueString:
		return v.s
	case ValueBytes:
		return fmt.Sprint(v.b)
	case ValueBoolean:
		return strconv.FormatBool(v.i != 0)
	}
	return "null"
}

// Equal reports whether two values are equal: of the same kind, an Int never
// equal to a Long, nor a Float to a Double; a float or a double by its bits,
// so that NaN equals NaN, whatever its payload, and 0.0 does not equal -0.0;
// bytes by their content.
func (v Value) Equal(other Value) bool {
	if v.kind != other.kind {
		return false
	}
	switch v.kind {
	case ValueInt, ValueLong, ValueBoolean:
		return v.i == other.i
	case ValueFloat:
		a, b := v.float32(), other.float32()
		return (a != a && b != b) || math.Float32bits(a) == math.Float32bits(b)
	case ValueDouble:
		return (v.f != v.f && other.f != other.f) || math.Float64bits(v.f) == math.Float64bits(other.f)
	case ValueString:
		return v.s == other.s
	case ValueBytes:
		return bytes.Equal(v.b, other.b)
	}
	return true
}

// GenericRecord is a record of a Type known only at runtime. It holds one
// Value per column, by index. A GenericRecord is not safe for concurrent
// changes.
type GenericRecord struct {
	recordType *Type
	values     []Value
}

// NewGenericRecord returns a record of t with every value null.
func NewGenericRecord(t *Type) *GenericRecord {
	return &GenericRecord{recordType: t, values: make([]Value, len(t.columns))}
}

// Type returns the record's type.
func (r *GenericRecord) Type() *Type { return r.recordType }

// Get returns the value of the column at index, and false if there is no
// such column.
func (r *GenericRecord) Get(index int) (Value, bool) {
	if index < 0 || index >= len(r.values) {
		return Value{}, false
	}
	return r.values[index], true
}

// GetByName returns the value of the named column, and false if there is no
// such column.
func (r *GenericRecord) GetByName(name string) (Value, bool) {
	return r.Get(r.recordType.ColumnIndex(name))
}

// Put sets the value of the column at index to v, converted with ValueOf.
// An index with no column fails ("index out of range [9] with length 2"),
// and so does a value ValueOf cannot convert ("A value of type struct {}
// cannot be put into column name"); the record is then unchanged. Whether
// the value suits the column is checked when the record is encoded.
func (r *GenericRecord) Put(index int, v any) error {
	column, err := r.columnAt(index)
	if err != nil {
		return err
	}
	value, ok := ValueOf(v)
	if !ok {
		return NewError(KindConfig, fmt.Sprintf("A value of type %T cannot be put into column %s", v, column.name))
	}
	r.values[index] = value
	return nil
}

// PutByName sets the value of the named column, as Put does. A name with
// no column fails with a message that the field does not exist.
func (r *GenericRecord) PutByName(name string, v any) error {
	index, err := r.indexOf(name)
	if err != nil {
		return err
	}
	return r.Put(index, v)
}

// PutNull sets the value of the column at index to null, failing as Put
// does if there is no such column.
func (r *GenericRecord) PutNull(index int) error { return r.Put(index, nil) }

// PutNullByName sets the value of the named column to null, failing as
// PutByName does if there is no such column.
func (r *GenericRecord) PutNullByName(name string) error { return r.PutByName(name, nil) }

// Int returns the Int value of the column at index.
func (r *GenericRecord) Int(index int) (int32, bool) { v, _ := r.Get(index); return v.AsInt() }

// Long returns the Long (or Int) value of the column at index.
func (r *GenericRecord) Long(index int) (int64, bool) { v, _ := r.Get(index); return v.AsLong() }

// Float returns the Float value of the column at index.
func (r *GenericRecord) Float(index int) (float32, bool) { v, _ := r.Get(index); return v.AsFloat() }

// Double returns the Double (or Float) value of the column at index.
func (r *GenericRecord) Double(index int) (float64, bool) { v, _ := r.Get(index); return v.AsDouble() }

// Str returns the String value of the column at index.
func (r *GenericRecord) Str(index int) (string, bool) { v, _ := r.Get(index); return v.AsString() }

// Bytes returns the Bytes value of the column at index.
func (r *GenericRecord) Bytes(index int) ([]byte, bool) { v, _ := r.Get(index); return v.AsBytes() }

// Bool returns whether the Int value of the column at index is not 0.
func (r *GenericRecord) Bool(index int) (bool, bool) { v, _ := r.Get(index); return v.AsBool() }

// IntByName returns the Int value of the named column.
func (r *GenericRecord) IntByName(name string) (int32, bool) {
	return r.Int(r.recordType.ColumnIndex(name))
}

// LongByName returns the Long (or Int) value of the named column.
func (r *GenericRecord) LongByName(name string) (int64, bool) {
	return r.Long(r.recordType.ColumnIndex(name))
}

// FloatByName returns the Float value of the named column.
func (r *GenericRecord) FloatByName(name string) (float32, bool) {
	return r.Float(r.recordType.ColumnIndex(name))
}

// DoubleByName returns the Double (or Float) value of the named column.
func (r *GenericRecord) DoubleByName(name string) (float64, bool) {
	return r.Double(r.recordType.ColumnIndex(name))
}

// StrByName returns the String value of the named column.
func (r *GenericRecord) StrByName(name string) (string, bool) {
	return r.Str(r.recordType.ColumnIndex(name))
}

// BytesByName returns the Bytes value of the named column.
func (r *GenericRecord) BytesByName(name string) ([]byte, bool) {
	return r.Bytes(r.recordType.ColumnIndex(name))
}

// BoolByName returns whether the Int value of the named column is not 0.
func (r *GenericRecord) BoolByName(name string) (bool, bool) {
	return r.Bool(r.recordType.ColumnIndex(name))
}

// Equal reports whether two records have equal types (Type.Equal) and
// equal values (Value.Equal). Two nil records are equal.
func (r *GenericRecord) Equal(other *GenericRecord) bool {
	if r == nil || other == nil {
		return r == other
	}
	return r.recordType.Equal(other.recordType) && slices.EqualFunc(r.values, other.values, Value.Equal)
}

// ToMap returns the record's values by column name, each as Value.Interface
// gives it.
func (r *GenericRecord) ToMap() map[string]any {
	m := make(map[string]any, len(r.values))
	for i, column := range r.recordType.columns {
		m[column.name] = r.values[i].Interface()
	}
	return m
}

// String describes the record as {"id":1,"name":"x"}: each column's name
// quoted by appendAvroString and its value written by appendAvroDatum.
func (r *GenericRecord) String() string {
	b := []byte{'{'}
	for i, column := range r.recordType.columns {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendAvroString(b, column.name)
		b = append(b, ':')
		b = appendAvroDatum(b, r.values[i])
	}
	return string(append(b, '}'))
}

// appendAvroDatum appends v as text: null; a number or a Boolean as
// Value.String writes it, except that a NaN or an infinity is quoted; a
// string quoted and escaped by appendAvroString; and bytes as a string of
// their ISO 8859-1 characters, escaped the same way.
func appendAvroDatum(b []byte, v Value) []byte {
	switch v.kind {
	case ValueFloat:
		if f := v.float32(); f != f || math.IsInf(float64(f), 0) {
			return append(append(append(b, '"'), formatFloat(f)...), '"')
		}
	case ValueDouble:
		if v.f != v.f || math.IsInf(v.f, 0) {
			return append(append(append(b, '"'), formatDouble(v.f)...), '"')
		}
	case ValueString:
		return appendAvroString(b, v.s)
	case ValueBytes:
		b = append(b, '"')
		for _, c := range v.b {
			b = appendAvroEscapedRune(b, rune(c))
		}
		return append(b, '"')
	}
	return append(b, v.String()...)
}

// appendAvroString appends s quoted: a quote and a backslash escaped,
// backspace, form feed, newline, carriage return and tab in their short
// forms, and every other character from U+0000 to U+001F, from U+007F to
// U+009F and from U+2000 to U+20FF as \uXXXX in upper case; anything else,
// and a byte that is not UTF-8, as it is.
func appendAvroString(b []byte, s string) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// Not UTF-8, so not a character: kept as it is
			b = append(b, s[i])
		} else {
			b = appendAvroEscapedRune(b, r)
		}
		i += size
	}
	return append(b, '"')
}

// appendAvroEscapedRune appends one character as appendAvroString writes it.
func appendAvroEscapedRune(b []byte, r rune) []byte {
	switch r {
	case '"':
		return append(b, '\\', '"')
	case '\\':
		return append(b, '\\', '\\')
	case '\b':
		return append(b, '\\', 'b')
	case '\f':
		return append(b, '\\', 'f')
	case '\n':
		return append(b, '\\', 'n')
	case '\r':
		return append(b, '\\', 'r')
	case '\t':
		return append(b, '\\', 't')
	}
	if r <= 0x1F || (r >= 0x7F && r <= 0x9F) || (r >= 0x2000 && r <= 0x20FF) {
		return append(b, '\\', 'u', jacksonHexDigits[r>>12&0xF], jacksonHexDigits[r>>8&0xF],
			jacksonHexDigits[r>>4&0xF], jacksonHexDigits[r&0xF])
	}
	return utf8.AppendRune(b, r)
}

// GetShardKeyValues returns the values of the record's shard key columns,
// or of its primary key columns when it has no shard key, for the
// BulkInserter to route the record by. A string is typed by its column
// (date, datetime, time, IPv4, decimal or UUID), a null is a Null, which the
// key is built with, and bytes are taken as an empty string.
func (r *GenericRecord) GetShardKeyValues() ShardKeyValues {
	indices := r.recordType.shardKeyIndices
	if len(indices) == 0 {
		indices = r.recordType.primaryKeyIndices
	}
	values := make(ShardKeyValues, 0, len(indices))
	for _, i := range indices {
		column := r.recordType.columns[i]
		values = append(values, ShardKeyColumnValue{column.name, shardKeyValueOf(r.values[i], column.columnType)})
	}
	return values
}

// encodeFailurePrefix starts the message of a record that could not be
// encoded.
const encodeFailurePrefix = "Could not encode object: "

// encodeFailureMessage is the message for a record that could not be
// encoded: err's own when it already says so, else the message after
// "Could not encode object: record :: ".
func encodeFailureMessage(err error) string {
	message := ErrorMessage(err)
	if strings.HasPrefix(message, encodeFailurePrefix) {
		return message
	}
	return encodeFailurePrefix + "record :: " + message
}

// appendAvro appends the record to dst in Avro binary form, each value as
// appendColumnValue writes it: a nullable column's value unconverted, into
// the union of its type and null; in any other column, a number converted to
// the column's type if that is int, long, float or double (see
// appendAvroValue), and a string or bytes written to a column of its own
// type. The first column whose value cannot be written fails the record,
// with a message naming the column's Avro field; dst is then returned
// unchanged.
func (r *GenericRecord) appendAvro(dst []byte) ([]byte, error) {
	start := len(dst)
	for i, column := range r.recordType.columns {
		var err error
		if dst, err = appendColumnValue(dst, column, r.recordType.fieldNames[i], r.values[i]); err != nil {
			return dst[:start], NewError(KindAvro, err.Error())
		}
	}
	return dst, nil
}

// appendColumnValue appends one column's value. A value that does not suit
// a column that is not nullable is named by its Go type; one that a nullable
// column's union refuses is named by its text (Value.String).
func appendColumnValue(b []byte, column *Column, field string, v Value) ([]byte, error) {
	avroType := column.baseType.AvroType()

	// A union is resolved by the value's own type, with no conversion
	if column.nullable {
		switch {
		case v.kind == ValueNull:
			return appendAvroLong(b, 1), nil
		case v.kind == valueKindOfBase[column.baseType]:
			return appendAvroValue(appendAvroLong(b, 0), column.baseType, v), nil
		}
		return b, fmt.Errorf(`%sField has incorrect data type in record :: Not in union ["%s","null"]: %s (field=%s)`,
			encodeFailurePrefix, avroType, v, field)
	}

	switch {
	case v.kind == ValueNull:
		return b, fmt.Errorf("%srecord :: null value for (non-nullable) %s at %s.%s",
			encodeFailurePrefix, avroType, recordName, field)
	case isNumberKind(v.kind) && column.baseType <= BaseTypeDouble,
		v.kind == ValueString && column.baseType == BaseTypeString,
		v.kind == ValueBytes && column.baseType == BaseTypeBytes:
		return appendAvroValue(b, column.baseType, v), nil
	}
	goType := fmt.Sprintf("%T", v.Interface())
	article := "a"
	if strings.HasPrefix(goType, "int") {
		article = "an"
	}
	return b, fmt.Errorf("%sField has incorrect data type in record :: value %s (%s %s) cannot be cast to expected type %s at %s.%s",
		encodeFailurePrefix, v, article, goType, avroType, recordName, field)
}

// valueKindOfBase is the kind of value a base type holds unconverted.
var valueKindOfBase = [...]ValueKind{ValueInt, ValueLong, ValueFloat, ValueDouble, ValueString, ValueBytes}

func isNumberKind(k ValueKind) bool {
	return k == ValueInt || k == ValueLong || k == ValueFloat || k == ValueDouble
}

// appendAvroValue appends v as a value of base, a number converted to an
// int, long, float or double: a long truncated to its low 32 bits, a
// floating point number cast to an integer by saturatingInt32 or
// saturatingInt64 (NaN as 0, a value beyond the integer's range as the
// nearest end of it, anything else truncated toward zero), and an integer
// rounded to the nearest float or double.
func appendAvroValue(b []byte, base ColumnBaseType, v Value) []byte {
	switch base {
	case BaseTypeInteger:
		var i int32
		switch v.kind {
		case ValueInt, ValueLong:
			i = int32(v.i)
		default:
			i = saturatingInt32(v.f)
		}
		return appendAvroLong(b, int64(i))
	case BaseTypeLong:
		l := v.i
		if v.kind == ValueFloat || v.kind == ValueDouble {
			l = saturatingInt64(v.f)
		}
		return appendAvroLong(b, l)
	case BaseTypeFloat:
		var f float32
		switch v.kind {
		case ValueInt, ValueLong:
			f = float32(v.i)
		case ValueFloat:
			f = v.float32()
		default:
			f = float32(v.f)
		}
		return binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
	case BaseTypeDouble:
		f := v.f
		if v.kind == ValueInt || v.kind == ValueLong {
			f = float64(v.i)
		}
		return binary.LittleEndian.AppendUint64(b, math.Float64bits(f))
	case BaseTypeString:
		return append(appendAvroLong(b, int64(len(v.s))), v.s...)
	}
	return append(appendAvroLong(b, int64(len(v.b))), v.b...)
}

// appendAvroLong appends a zig-zag variable-length long.
func appendAvroLong(b []byte, v int64) []byte {
	return binary.AppendUvarint(b, uint64(v<<1)^uint64(v>>63))
}

// DecodeGenericRecord decodes a record of t from its Avro binary form.
// Records are read by position: a record must have been written with t's
// columns, in order.
func DecodeGenericRecord(t *Type, data []byte) (*GenericRecord, error) {
	r := &avroReader{data: data}
	record := &GenericRecord{recordType: t, values: make([]Value, len(t.columns))}
	for i, column := range t.columns {
		v, err := readColumnValue(r, column)
		if err != nil {
			return nil, readFailure(err)
		}
		record.values[i] = v
	}
	return record, nil
}

// DecodeGenericRecords decodes records of t from their Avro binary forms.
func DecodeGenericRecords(t *Type, data [][]byte) ([]*GenericRecord, error) {
	return decodeAll(data, func(b []byte) (*GenericRecord, error) { return DecodeGenericRecord(t, b) })
}

// readColumnValue reads one column's value, as the column's field in its
// type's schema gives it.
func readColumnValue(r *avroReader, column *Column) (Value, error) {
	if column.nullable {
		index, err := r.readInt()
		if err != nil {
			return Value{}, err
		}
		switch index {
		case 0:
		case 1:
			return Value{}, nil
		default:
			return Value{}, fmt.Errorf("union branch %d out of range", index)
		}
	}
	switch column.baseType {
	case BaseTypeInteger:
		v, err := r.readInt()
		return IntValue(v), err
	case BaseTypeLong:
		v, err := r.readLong()
		return LongValue(v), err
	case BaseTypeFloat:
		v, err := r.readFloat()
		return FloatValue(v), err
	case BaseTypeDouble:
		v, err := r.readDouble()
		return DoubleValue(v), err
	case BaseTypeString:
		v, err := r.readString()
		return StringValue(v), err
	}
	v, err := r.readBytes()
	return BytesValue(v), err
}

// dynamicResponse is a dynamic (column-wise) response read: its schema and
// the fields of its data, the data columns followed by the column headers
// and the column data types.
type dynamicResponse struct {
	fields []any
	data   []avroDatum
}

// decodeDynamic reads a dynamic response's data against its schema.
func decodeDynamic(schemaString string, data []byte) (*dynamicResponse, error) {
	schema, node, err := parseAvroSchema(schemaString)
	if err != nil {
		return nil, NewError(KindAPI, "Schema is invalid.")
	}
	object, _ := schema.(map[string]any)
	if node.resolved().kind != avroRecord {
		return nil, NewError(KindAPI, "Schema must be of type record.")
	}
	datum, err := decodeAvroDatum(node, data)
	if err != nil {
		return nil, err
	}
	if datum.compound != avroRecord {
		return nil, NewError(KindAPI, "Could not decode object")
	}
	fields, _ := object["fields"].([]any)
	return &dynamicResponse{fields: fields, data: datum.items}, nil
}

// column returns the items of data field i, if it is an array.
func (d *dynamicResponse) column(i int) []avroDatum {
	if i < 0 || i >= len(d.data) || d.data[i].compound != avroArray {
		return nil
	}
	return d.data[i].items
}

// strings returns data field i as strings, "" for an item that is not one.
func (d *dynamicResponse) strings(i int) []string {
	items := d.column(i)
	result := make([]string, len(items))
	for j := range items {
		if items[j].compound == 0 && items[j].value.kind == ValueString {
			result[j] = items[j].value.s
		}
	}
	return result
}

// dynamicTypeProperties are the data types a dynamic response names that
// become a column's property as they are.
var dynamicTypeProperties = map[string]bool{
	"boolean": true, "char1": true, "char2": true, "char4": true, "char8": true, "char16": true, "char32": true,
	"char64": true, "char128": true, "char256": true, "date": true, "datetime": true, "int8": true, "int16": true,
	"ipv4": true, "json": true, "time": true, "timestamp": true, "ulong": true, "uuid": true, "wkt": true,
}

// recordType builds the type of a dynamic response.
func (d *dynamicResponse) recordType() (*Type, error) {
	fieldCount := len(d.fields) - 2
	if fieldCount < 0 {
		fieldCount = 0
	}
	expressions := d.strings(fieldCount)
	types := d.strings(fieldCount + 1)
	recordCount := len(d.column(0))
	if len(expressions) < fieldCount {
		return nil, NewError(KindAPI, "Every field must have a corresponding expression.")
	}
	if len(types) < fieldCount {
		return nil, NewError(KindAPI, "Every field must have a corresponding type.")
	}

	avroTypeName := func(schema any) string {
		if name, ok := schema.(string); ok {
			return name
		}
		object, _ := schema.(map[string]any)
		name, _ := object["type"].(string)
		return name
	}

	columns := make([]*Column, 0, fieldCount)
	for i := 0; i < fieldCount; i++ {
		field, _ := d.fields[i].(map[string]any)
		fieldName, _ := field["name"].(string)
		fieldSchema, _ := field["type"].(map[string]any)
		if arrayType, _ := fieldSchema["type"].(string); arrayType != "array" {
			return nil, NewError(KindAPI, fmt.Sprintf("Field %s must be of type array.", fieldName))
		}

		var properties []string
		var itemType string
		if members, ok := fieldSchema["items"].([]any); ok {
			if len(members) != 2 || avroTypeName(members[1]) != "null" {
				return nil, NewError(KindAPI, fmt.Sprintf("Field %s has invalid type.", fieldName))
			}
			properties = append(properties, "nullable")
			itemType = avroTypeName(members[0])
		} else {
			itemType = avroTypeName(fieldSchema["items"])
		}
		baseType, ok := baseTypeOfAvro(itemType)
		if !ok {
			return nil, NewError(KindAPI, fmt.Sprintf(
				"Field %s must be of type bytes, double, float, int, long or string.", fieldName))
		}
		if len(d.column(i)) != recordCount {
			return nil, NewError(KindAPI, "Fields must all have the same number of elements.")
		}

		// A header that repeats an earlier column's name takes the first
		// free suffix, skipping names later headers will claim
		name := expressions[i]
		if columnNamed(columns, name) {
			for n := 2; ; n++ {
				candidate := expressions[i] + "_" + strconv.Itoa(n)
				taken := columnNamed(columns, candidate)
				for _, later := range expressions[i+1 : fieldCount] {
					taken = taken || later == candidate
				}
				if !taken {
					name = candidate
					break
				}
			}
		}

		switch dataType := types[i]; {
		case dynamicTypeProperties[dataType]:
			properties = append(properties, dataType)
		case dataType == "geometry":
			// WKT columns can be reported as geometry
			properties = append(properties, "wkt")
		case strings.HasPrefix(dataType, "array"), strings.HasPrefix(dataType, "vector"),
			strings.HasPrefix(dataType, "decimal"):
			properties = append(properties, dataType)
		}

		column, err := newColumn(name, baseType, properties)
		if err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	return NewType("", columns...)
}

func columnNamed(columns []*Column, name string) bool {
	for _, column := range columns {
		if column.name == name {
			return true
		}
	}
	return false
}

// records returns the rows of a dynamic response, typed by t. Row r's value
// of column c is item r of data column c, null where there is none.
func (d *dynamicResponse) records(t *Type) []*GenericRecord {
	recordCount := len(d.column(0))
	columns := make([][]avroDatum, len(t.columns))
	for c := range columns {
		columns[c] = d.column(c)
	}
	records := make([]*GenericRecord, recordCount)
	for row := range records {
		values := make([]Value, len(columns))
		for c, items := range columns {
			if row < len(items) {
				values[c] = items[row].recordValue()
			}
		}
		records[row] = &GenericRecord{recordType: t, values: values}
	}
	return records
}

// NewTypeFromDynamicSchema returns the type of a dynamic (column-wise)
// response, such as /execute/sql's, from its schema and its binary data.
//
// The schema's fields are arrays, one per column, followed by the column
// headers and the column data types, which the data carries. A column is
// named by its header, with _2, _3, ... added where a header repeats, and
// its data type becomes its sub-type property (geometry as wkt). The type's
// label is empty.
func NewTypeFromDynamicSchema(schemaString string, data []byte) (*Type, error) {
	response, err := decodeDynamic(schemaString, data)
	if err != nil {
		return nil, err
	}
	return response.recordType()
}

// TransposeDynamic returns the records of a dynamic (column-wise) response,
// one per row, typed by t, the type NewTypeFromDynamicSchema gives the
// response.
func TransposeDynamic(schemaString string, data []byte, t *Type) ([]*GenericRecord, error) {
	response, err := decodeDynamic(schemaString, data)
	if err != nil {
		return nil, err
	}
	return response.records(t), nil
}

// decodeDynamicResponse returns the type and the records of a dynamic
// response, reading its data once.
func decodeDynamicResponse(schemaString string, data []byte) (*Type, []*GenericRecord, error) {
	response, err := decodeDynamic(schemaString, data)
	if err != nil {
		return nil, nil, err
	}
	t, err := response.recordType()
	if err != nil {
		return nil, nil, err
	}
	return t, response.records(t), nil
}

// BulkInsertStats are the counts of a bulk insertion.
type BulkInsertStats struct {
	// RecordsInserted is the number of records inserted.
	RecordsInserted int64
	// RecordsUpdated is the number of records that updated existing ones.
	RecordsUpdated int64
	// RecordsFailed is the number of records that could not be inserted.
	RecordsFailed int64
	// ElapsedMs is how long the insertion took, in milliseconds.
	ElapsedMs uint64
	// RecordsPerSecond is the insertion rate.
	RecordsPerSecond float64
}
