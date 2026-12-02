package kinetica

import (
	"strconv"
)

// Typed shard key values: the values of a record's key columns, which a
// RecordKeyBuilder encodes into a RecordKey and a RecordRetriever writes into
// its lookup filter.

// ShardKeyValueType is the type of a ShardKeyValue. The types group as key
// columns take them: Int, Int8 and Int16 are one 32-bit integer type to a
// key column, Long and Timestamp one 64-bit integer type, Float, Double and
// Boolean each their own, Null a null, and the text types all text.
type ShardKeyValueType int

const (
	// ShardKeyInt is a 32-bit integer, IntVal.
	ShardKeyInt ShardKeyValueType = iota
	// ShardKeyLong is a 64-bit integer, LongVal.
	ShardKeyLong
	// ShardKeyFloat is a 32-bit floating point number, FloatVal.
	ShardKeyFloat
	// ShardKeyDouble is a 64-bit floating point number, DoubleVal.
	ShardKeyDouble
	// ShardKeyString is text, StringVal.
	ShardKeyString
	// ShardKeyDate is a date as text (YYYY-MM-DD), StringVal.
	ShardKeyDate
	// ShardKeyIPv4 is an IPv4 address as text, StringVal.
	ShardKeyIPv4
	// ShardKeyDecimal is a decimal as text, StringVal.
	ShardKeyDecimal
	// ShardKeyBoolean is a boolean, BoolVal.
	ShardKeyBoolean
	// ShardKeyInt8 is an 8-bit integer, Int8Val.
	ShardKeyInt8
	// ShardKeyInt16 is a 16-bit integer, Int16Val.
	ShardKeyInt16
	// ShardKeyTimestamp is a timestamp in milliseconds since the epoch,
	// LongVal.
	ShardKeyTimestamp
	// ShardKeyDateTime is a datetime as text (YYYY-MM-DD HH:MM:SS[.mmm]),
	// StringVal.
	ShardKeyDateTime
	// ShardKeyTime is a time of day as text (HH:MM:SS[.mmm]), StringVal.
	ShardKeyTime
	// ShardKeyUUID is a UUID as text, StringVal.
	ShardKeyUUID
	// ShardKeyUlong is an unsigned long as text, StringVal.
	ShardKeyUlong
	// ShardKeyNull is a null value. It comes last, so that the other types
	// keep their values.
	ShardKeyNull
)

// ShardKeyValue is a typed shard key value. Make one with the NewShardKey
// functions. The zero ShardKeyValue is Int 0; a null is NewShardKeyNull.
type ShardKeyValue struct {
	// Type is the type of the value, which says which field holds it.
	Type ShardKeyValueType
	// IntVal holds an Int.
	IntVal int32
	// LongVal holds a Long or a Timestamp.
	LongVal int64
	// FloatVal holds a Float.
	FloatVal float32
	// DoubleVal holds a Double.
	DoubleVal float64
	// StringVal holds a String, Date, IPv4, Decimal, DateTime, Time, UUID
	// or Ulong.
	StringVal string
	// BoolVal holds a Boolean.
	BoolVal bool
	// Int8Val holds an Int8.
	Int8Val int8
	// Int16Val holds an Int16.
	Int16Val int16
}

// NewShardKeyInt creates a new ShardKeyValue for an int32.
func NewShardKeyInt(v int32) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyInt, IntVal: v}
}

// NewShardKeyLong creates a new ShardKeyValue for an int64.
func NewShardKeyLong(v int64) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyLong, LongVal: v}
}

// NewShardKeyFloat creates a new ShardKeyValue for a float32.
func NewShardKeyFloat(v float32) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyFloat, FloatVal: v}
}

// NewShardKeyDouble creates a new ShardKeyValue for a float64.
func NewShardKeyDouble(v float64) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyDouble, DoubleVal: v}
}

// NewShardKeyString creates a new ShardKeyValue for a string.
func NewShardKeyString(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyString, StringVal: v}
}

// NewShardKeyDate creates a new ShardKeyValue for a date string (YYYY-MM-DD).
func NewShardKeyDate(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyDate, StringVal: v}
}

// NewShardKeyIPv4 creates a new ShardKeyValue for an IPv4 address.
func NewShardKeyIPv4(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyIPv4, StringVal: v}
}

// NewShardKeyDecimal creates a new ShardKeyValue for a decimal string.
func NewShardKeyDecimal(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyDecimal, StringVal: v}
}

// NewShardKeyBoolean creates a new ShardKeyValue for a boolean.
func NewShardKeyBoolean(v bool) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyBoolean, BoolVal: v}
}

// NewShardKeyInt8 creates a new ShardKeyValue for an int8.
func NewShardKeyInt8(v int8) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyInt8, Int8Val: v}
}

// NewShardKeyInt16 creates a new ShardKeyValue for an int16.
func NewShardKeyInt16(v int16) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyInt16, Int16Val: v}
}

// NewShardKeyTimestamp creates a new ShardKeyValue for a timestamp (milliseconds since epoch).
func NewShardKeyTimestamp(v int64) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyTimestamp, LongVal: v}
}

// NewShardKeyDateTime creates a new ShardKeyValue for a datetime string.
func NewShardKeyDateTime(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyDateTime, StringVal: v}
}

// NewShardKeyTime creates a new ShardKeyValue for a time string.
func NewShardKeyTime(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyTime, StringVal: v}
}

// NewShardKeyUUID creates a new ShardKeyValue for a UUID string.
func NewShardKeyUUID(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyUUID, StringVal: v}
}

// NewShardKeyUlong creates a new ShardKeyValue for an unsigned long string.
func NewShardKeyUlong(v string) ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyUlong, StringVal: v}
}

// NewShardKeyNull creates a null ShardKeyValue. A key column whose value is
// null is keyed as zeros of the column's width, and looked up as
// is_null(column).
func NewShardKeyNull() ShardKeyValue {
	return ShardKeyValue{Type: ShardKeyNull}
}

// IsNull reports whether the value is a null.
func (v ShardKeyValue) IsNull() bool {
	return v.Type == ShardKeyNull
}

// text returns the value of one of the eight text types (String, Date,
// IPv4, Decimal, DateTime, Time, UUID and Ulong), which are held as text,
// and false for any other type.
func (v ShardKeyValue) text() (string, bool) {
	switch v.Type {
	case ShardKeyString, ShardKeyDate, ShardKeyIPv4, ShardKeyDecimal, ShardKeyDateTime, ShardKeyTime, ShardKeyUUID,
		ShardKeyUlong:
		return v.StringVal, true
	}
	return "", false
}

// goType returns the name of the Go type that holds the value, for the
// message of a value its column does not take: int32, int8, int16, int64
// (a Long or a Timestamp), float32, float64, bool, string (any of the text
// types) or nil (a Null).
func (v ShardKeyValue) goType() string {
	switch v.Type {
	case ShardKeyInt:
		return "int32"
	case ShardKeyInt8:
		return "int8"
	case ShardKeyInt16:
		return "int16"
	case ShardKeyLong, ShardKeyTimestamp:
		return "int64"
	case ShardKeyFloat:
		return "float32"
	case ShardKeyDouble:
		return "float64"
	case ShardKeyBoolean:
		return "bool"
	case ShardKeyNull:
		return "nil"
	}
	if _, ok := v.text(); ok {
		return "string"
	}
	return v.Type.String()
}

// keyText returns the value's text: an integer in decimal, a Float or
// Double as formatFloat and formatDouble write it (always with a fraction,
// and in E notation below 10^-3 and from 10^7 on: 1.0, 1.0E10), true or
// false, "null", or the text itself.
func (v ShardKeyValue) keyText() string {
	switch v.Type {
	case ShardKeyInt:
		return strconv.FormatInt(int64(v.IntVal), 10)
	case ShardKeyInt8:
		return strconv.FormatInt(int64(v.Int8Val), 10)
	case ShardKeyInt16:
		return strconv.FormatInt(int64(v.Int16Val), 10)
	case ShardKeyLong, ShardKeyTimestamp:
		return strconv.FormatInt(v.LongVal, 10)
	case ShardKeyFloat:
		return formatFloat(v.FloatVal)
	case ShardKeyDouble:
		return formatDouble(v.DoubleVal)
	case ShardKeyBoolean:
		return strconv.FormatBool(v.BoolVal)
	case ShardKeyNull:
		return "null"
	}
	text, _ := v.text()
	return text
}

// shardKeyValueTypeNames are the names String gives the types.
var shardKeyValueTypeNames = [...]string{"Int", "Long", "Float", "Double", "String", "Date", "IPv4", "Decimal",
	"Boolean", "Int8", "Int16", "Timestamp", "DateTime", "Time", "UUID", "Ulong", "Null"}

// String returns the type's name, such as "Int" or "UUID".
func (t ShardKeyValueType) String() string {
	if t >= 0 && int(t) < len(shardKeyValueTypeNames) {
		return shardKeyValueTypeNames[t]
	}
	return "ShardKeyValueType(" + strconv.Itoa(int(t)) + ")"
}

// String describes the value with its type, such as Int(7), UUID("...") or
// Null.
func (v ShardKeyValue) String() string {
	switch v.Type {
	case ShardKeyNull:
		return "Null"
	case ShardKeyString, ShardKeyDate, ShardKeyIPv4, ShardKeyDecimal, ShardKeyDateTime, ShardKeyTime, ShardKeyUUID,
		ShardKeyUlong:
		return v.Type.String() + "(" + strconv.Quote(v.StringVal) + ")"
	}
	return v.Type.String() + "(" + v.keyText() + ")"
}

// ShardKeyColumnValue is the value of one key column.
type ShardKeyColumnValue struct {
	// Column is the name of the column.
	Column string
	// Value is its value.
	Value ShardKeyValue
}

// ShardKeyValues is a slice of column name to ShardKeyValue pairs.
type ShardKeyValues []ShardKeyColumnValue

// ShardKeyExtractor is an interface for extracting shard key values from a record.
// Records must implement this interface to enable shard-aware routing with typed values.
type ShardKeyExtractor interface {
	// GetShardKeyValues returns shard key column names and their typed values.
	// Only columns that are part of the shard key need to be included; a
	// key column that is left out is taken as null.
	GetShardKeyValues() ShardKeyValues
}

// shardKeyValueOf returns a record value as the key value of a column of
// columnType: each number as its own type, text typed by its column (date,
// datetime, time, IPv4, decimal or UUID, otherwise String), null as Null,
// and bytes as an empty String.
func shardKeyValueOf(v Value, columnType ColumnType) ShardKeyValue {
	switch v.kind {
	case ValueInt:
		return NewShardKeyInt(int32(v.i))
	case ValueLong:
		return NewShardKeyLong(v.i)
	case ValueFloat:
		return NewShardKeyFloat(v.float32())
	case ValueDouble:
		return NewShardKeyDouble(v.f)
	case ValueString:
		switch columnType {
		case ColumnTypeDate:
			return NewShardKeyDate(v.s)
		case ColumnTypeDateTime:
			return NewShardKeyDateTime(v.s)
		case ColumnTypeTime:
			return NewShardKeyTime(v.s)
		case ColumnTypeIPv4:
			return NewShardKeyIPv4(v.s)
		case ColumnTypeDecimal:
			return NewShardKeyDecimal(v.s)
		case ColumnTypeUUID:
			return NewShardKeyUUID(v.s)
		}
		return NewShardKeyString(v.s)
	case ValueBytes:
		return NewShardKeyString("")
	case ValueBoolean:
		return NewShardKeyBoolean(v.i != 0)
	}
	return NewShardKeyNull()
}
