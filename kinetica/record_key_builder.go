package kinetica

// Building the shard key of a record, and the filter expression that looks
// a key up.
//
// Both the ingest path (a BulkInserter routing a record) and the lookup path
// (a RecordRetriever routing a key) encode values through addShardValue, so
// that a record is looked up on the rank it was inserted to.

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// unshardableValueMessage is the message for a record whose key cannot be
// built.
const unshardableValueMessage = "Unable to calculate shard/primary key; please check data for unshardable values"

// keyColumn is one column of a table's key, resolved once from the table's
// type: its name, its type, and a decimal column's precision and scale.
type keyColumn struct {
	name       string
	columnType ColumnType
	precision  int
	scale      int
}

// newKeyColumn resolves a key column by the column's type (its base type
// refined by its properties, as Column.ColumnType gives it). Array, JSON,
// vector, WKT, WKB and bytes columns cannot be a key, and are refused, naming
// the column's type.
func newKeyColumn(column *Column) (keyColumn, error) {
	key := keyColumn{name: column.Name(), columnType: column.ColumnType()}
	switch key.columnType {
	case ColumnTypeBoolean, ColumnTypeInt8, ColumnTypeInt16, ColumnTypeInteger, ColumnTypeLong, ColumnTypeFloat,
		ColumnTypeDouble, ColumnTypeTimestamp, ColumnTypeDateTime, ColumnTypeDate, ColumnTypeTime, ColumnTypeIPv4,
		ColumnTypeUUID, ColumnTypeULong, ColumnTypeString, ColumnTypeChar1, ColumnTypeChar2, ColumnTypeChar4,
		ColumnTypeChar8, ColumnTypeChar16, ColumnTypeChar32, ColumnTypeChar64, ColumnTypeChar128, ColumnTypeChar256:
		return key, nil
	case ColumnTypeDecimal:
		key.precision, key.scale = column.DecimalPrecision(), column.DecimalScale()
		return key, nil
	}
	return keyColumn{}, NewError(KindConfig, fmt.Sprintf("Cannot use column <%s> as a key; type/property <%s>",
		column.Name(), key.columnType))
}

// charLength returns the length of a charN type, and 0 for any other type.
func charLength(columnType ColumnType) int {
	switch columnType {
	case ColumnTypeChar1:
		return 1
	case ColumnTypeChar2:
		return 2
	case ColumnTypeChar4:
		return 4
	case ColumnTypeChar8:
		return 8
	case ColumnTypeChar16:
		return 16
	case ColumnTypeChar32:
		return 32
	case ColumnTypeChar64:
		return 64
	case ColumnTypeChar128:
		return 128
	case ColumnTypeChar256:
		return 256
	}
	return 0
}

// keySize returns the number of key bytes the column contributes, which
// must agree with what addShardValue writes for it.
func (c keyColumn) keySize() int {
	switch c.columnType {
	case ColumnTypeBoolean, ColumnTypeInt8:
		return 1
	case ColumnTypeInt16:
		return 2
	case ColumnTypeInteger, ColumnTypeFloat, ColumnTypeDate, ColumnTypeIPv4, ColumnTypeTime:
		return 4
	case ColumnTypeLong, ColumnTypeDouble, ColumnTypeDateTime, ColumnTypeTimestamp, ColumnTypeULong, ColumnTypeString:
		return 8
	case ColumnTypeUUID:
		return 16
	case ColumnTypeDecimal:
		return decimalKeySize(c.precision)
	}
	return charLength(c.columnType)
}

// isTextKey reports whether the column is a text column: charN, date,
// datetime, decimal, IPv4, string, time and UUID. (A ulong column takes text
// too, but is written differently in a filter.)
func (c keyColumn) isTextKey() bool {
	switch c.columnType {
	case ColumnTypeDate, ColumnTypeDateTime, ColumnTypeDecimal, ColumnTypeIPv4, ColumnTypeString, ColumnTypeTime,
		ColumnTypeUUID:
		return true
	}
	return charLength(c.columnType) > 0
}

// goType returns the name of the Go type a value for the column must be
// held as, for the message of a value of another type: int32 for an int,
// int8 or int16 column, int64 for a long or timestamp column, float32,
// float64 and bool for a float, double and boolean column, and string for
// the others.
func (c keyColumn) goType() string {
	switch c.columnType {
	case ColumnTypeInteger, ColumnTypeInt8, ColumnTypeInt16:
		return "int32"
	case ColumnTypeLong, ColumnTypeTimestamp:
		return "int64"
	case ColumnTypeFloat:
		return "float32"
	case ColumnTypeDouble:
		return "float64"
	case ColumnTypeBoolean:
		return "bool"
	}
	return "string"
}

// keyValueConversionMessage is the message of a key value of Go type from
// where one of Go type to is needed, in the words of Go's failed type
// assertion.
func keyValueConversionMessage(from, to string) string {
	return fmt.Sprintf("interface conversion: interface {} is %s, not %s", from, to)
}

// castError is the error of value, given where a value of Go type to is
// needed, being of another type.
func castError(value *ShardKeyValue, to string) error {
	return NewError(KindConfig, keyValueConversionMessage(value.goType(), to))
}

// notADecimalNumber is the error for a NaN or an infinity given to a decimal
// column, whose text starts with first.
func notADecimalNumber(first byte) error {
	return NewError(KindConfig, fmt.Sprintf(
		"Character %c is neither a decimal digit number, decimal point, nor \"e\" notation exponential mark.", first))
}

// addShardValue appends one key value to key, encoded for its column: the
// single dispatch from column type to encoding, which both the ingest and
// the lookup paths come through, so that a record is looked up on the rank
// it was inserted to.
//
// A nil value, one the record did not supply, or a Null is keyed as a null:
// zeros of the column's width (a null string is a zero long, not the hash of
// ""). Otherwise the value must be of a type its column takes, or this
// fails, naming the value's Go type and the one needed in the words of Go's
// failed type assertion: an int, int8 or int16 column takes an Int, Int8 or
// Int16; a long or timestamp column a Long or Timestamp; a float column a
// Float and a double column a Double; the text columns, ulong included, any
// of the text types; a boolean column anything, converted as keyBooleanValue
// does; and a decimal column text, or a number, converted as keyDecimalText
// does. Text that does not parse as its type (a malformed date, say) is not
// an error: it is keyed as zero and, unless its column is a decimal, leaves
// the key invalid.
//
// It fails for a value the key refuses: an unsigned long that is not one, or
// a decimal column whose precision or scale is impossible. The errors are
// KindConfig.
func addShardValue(key *RecordKey, column keyColumn, value *ShardKeyValue) error {
	if value == nil || value.IsNull() {
		if column.columnType == ColumnTypeDecimal {
			// The decimal column is checked even for a null
			key.AddNullDecimal(column.precision, column.scale)
		} else {
			key.AddNull(column.keySize())
		}
		return key.Err()
	}

	integer := func() (int32, error) {
		switch value.Type {
		case ShardKeyInt:
			return value.IntVal, nil
		case ShardKeyInt8:
			return int32(value.Int8Val), nil
		case ShardKeyInt16:
			return int32(value.Int16Val), nil
		}
		return 0, castError(value, "int32")
	}
	long := func() (int64, error) {
		if value.Type == ShardKeyLong || value.Type == ShardKeyTimestamp {
			return value.LongVal, nil
		}
		return 0, castError(value, "int64")
	}
	text := func() (string, error) {
		if text, ok := value.text(); ok {
			return text, nil
		}
		return "", castError(value, "string")
	}

	switch column.columnType {
	case ColumnTypeInteger:
		v, err := integer()
		if err != nil {
			return err
		}
		key.AddInt(v)
	case ColumnTypeInt8:
		// int8 and int16 keep the low bits
		v, err := integer()
		if err != nil {
			return err
		}
		key.AddInt8(int8(v))
	case ColumnTypeInt16:
		v, err := integer()
		if err != nil {
			return err
		}
		key.AddInt16(int16(v))
	case ColumnTypeLong:
		v, err := long()
		if err != nil {
			return err
		}
		key.AddLong(v)
	case ColumnTypeTimestamp:
		v, err := long()
		if err != nil {
			return err
		}
		key.AddTimestamp(v)
	case ColumnTypeFloat:
		if value.Type != ShardKeyFloat {
			return castError(value, "float32")
		}
		key.AddFloat(value.FloatVal)
	case ColumnTypeDouble:
		if value.Type != ShardKeyDouble {
			return castError(value, "float64")
		}
		key.AddDouble(value.DoubleVal)
	case ColumnTypeBoolean:
		key.AddBoolean(keyBooleanValue(value))
	case ColumnTypeDecimal:
		decimal, err := keyDecimalText(value, column.scale)
		if err != nil {
			return err
		}
		key.AddDecimal(decimal, column.precision, column.scale)
	default:
		v, err := text()
		if err != nil {
			return err
		}
		switch column.columnType {
		case ColumnTypeDateTime:
			key.AddDateTime(v)
		case ColumnTypeTime:
			key.AddTime(v)
		case ColumnTypeUUID:
			key.AddUUID(v)
		case ColumnTypeULong:
			key.AddUlong(v)
		case ColumnTypeIPv4:
			key.AddIPv4(v)
		case ColumnTypeDate:
			key.AddDate(v)
		case ColumnTypeString:
			key.AddString(v)
		default:
			length := charLength(column.columnType)
			if length == 0 {
				// The builder admits no other type; see newKeyColumn
				return NewError(KindInternal, fmt.Sprintf("no key encoding for column <%s> of type %s",
					column.name, column.columnType))
			}
			key.AddChar(v, length)
		}
	}
	return key.Err()
}

// keyBooleanValue converts a boolean column's key value: a Boolean as
// itself, a number as true unless its int value is 0 (a long cut to its low
// 32 bits, a float or double truncated toward zero), and text as true only
// for "true" in any case.
func keyBooleanValue(value *ShardKeyValue) bool {
	switch value.Type {
	case ShardKeyBoolean:
		return value.BoolVal
	case ShardKeyInt:
		return value.IntVal != 0
	case ShardKeyInt8:
		return value.Int8Val != 0
	case ShardKeyInt16:
		return value.Int16Val != 0
	case ShardKeyLong, ShardKeyTimestamp:
		return int32(value.LongVal) != 0
	case ShardKeyFloat:
		return saturatingInt32(float64(value.FloatVal)) != 0
	case ShardKeyDouble:
		return saturatingInt32(value.DoubleVal) != 0
	}
	text, _ := value.text()
	return equalFoldSimple(text, "true")
}

// keyDecimalText converts a decimal column's key value: text is used as it
// is, and a number is put at the column's scale, failing if that would drop
// a digit, and written out as text. A Boolean is refused, and so is a NaN or
// an infinity, which no decimal holds. A Float is widened to a double first,
// so it has a double's digits (0.1 is 0.10000000149011612).
func keyDecimalText(value *ShardKeyValue, scale int) (string, error) {
	var number string
	switch value.Type {
	case ShardKeyBoolean:
		return "", NewError(KindConfig, "Unsupported type: bool. Expected float64, float32, or a decimal string.")
	case ShardKeyInt, ShardKeyInt8, ShardKeyInt16, ShardKeyLong, ShardKeyTimestamp:
		number = value.keyText()
	case ShardKeyFloat, ShardKeyDouble:
		v := value.DoubleVal
		if value.Type == ShardKeyFloat {
			v = float64(value.FloatVal)
		}
		switch {
		case math.IsNaN(v):
			return "", notADecimalNumber('N')
		case math.IsInf(v, 0):
			return "", notADecimalNumber('I')
		}
		number = formatDouble(v)
	default:
		if text, ok := value.text(); ok {
			return text, nil
		}
		return "", castError(value, "string")
	}
	text, ok := numberTextAtScale(number, scale)
	if !ok {
		return "", NewError(KindConfig, "Rounding necessary")
	}
	return text, nil
}

// RecordKeyBuilder builds the shard keys of the records of one type, and
// the filter expressions that look them up.
//
// The key columns are the type's shard key columns, or its primary key
// columns when it has no shard key (never both), in the type's column
// order. A type with neither is randomly sharded, and has no key.
type RecordKeyBuilder struct {
	columns []keyColumn
	// shardColIndices are the key columns' indices in the type.
	shardColIndices []int
	// bufferSize is the size of a key: the sum of the key columns' sizes.
	bufferSize int
}

// NewRecordKeyBuilder builds keys for records of t: on t's shard key
// columns, or on its primary key columns when it has no shard key. It fails
// (KindConfig) for a key column that cannot be a key: an array, JSON,
// vector, WKT, WKB or bytes column.
func NewRecordKeyBuilder(t *Type) (*RecordKeyBuilder, error) {
	if t == nil {
		return nil, NewError(KindConfig, "No record type given for the key builder")
	}
	columns := t.Columns()
	indices := t.ShardKeyIndices()
	if len(indices) == 0 {
		indices = t.PrimaryKeyIndices()
	}
	builder := &RecordKeyBuilder{columns: make([]keyColumn, 0, len(indices)), shardColIndices: indices}
	for _, index := range indices {
		column, err := newKeyColumn(columns[index])
		if err != nil {
			return nil, err
		}
		builder.columns = append(builder.columns, column)
		builder.bufferSize += column.keySize()
	}
	return builder, nil
}

// HasKey reports whether the type has a key, shard or primary, to build keys
// from: false for a randomly sharded table.
func (b *RecordKeyBuilder) HasKey() bool {
	return len(b.columns) > 0
}

// ColumnNames returns the names of the key columns, in key order.
func (b *RecordKeyBuilder) ColumnNames() []string {
	names := make([]string, len(b.columns))
	for i, column := range b.columns {
		names[i] = column.name
	}
	return names
}

// ColumnIndices returns the indices of the key columns in the type, in key
// order.
func (b *RecordKeyBuilder) ColumnIndices() []int {
	return append([]int(nil), b.shardColIndices...)
}

// Build builds the key of the given key values, one per key column in key
// order, for a lookup. It returns nil, nil when the type has no key.
//
// It fails (KindConfig) for a count that is not the number of key columns
// ("Incorrect number of key values specified."), a value of a type its column
// does not accept (see BuildFromShardKeyValues), and a UUID that does not
// parse as one, which an ingest would key as zero: nothing will substitute a
// usable value for one given expressly to be looked up. Other text that does
// not parse as its type is keyed as zero.
func (b *RecordKeyBuilder) Build(values []ShardKeyValue) (*RecordKey, error) {
	if !b.HasKey() {
		return nil, nil
	}
	if len(values) != len(b.columns) {
		return nil, NewError(KindConfig, "Incorrect number of key values specified.")
	}
	key := NewRecordKey(b.bufferSize)
	for i, column := range b.columns {
		if err := addShardValue(key, column, &values[i]); err != nil {
			return nil, err
		}
	}
	if reason := key.InvalidReason(); reason != "" {
		return nil, NewError(KindConfig, reason)
	}
	key.ComputeHashes()
	return key, nil
}

// BuildFromShardKeyValues builds the key of a record from its key values,
// by column name, as a ShardKeyExtractor gives them, for an ingest. It
// returns nil, nil when the type has no key.
//
// A key column the values do not name is taken as null. Values in key order
// are matched fastest. Each value must be of a type its column takes:
//   - an int, int8 or int16 column takes an Int, Int8 or Int16, kept to its
//     low 8 or 16 bits for int8 and int16;
//   - a long or timestamp column takes a Long or a Timestamp;
//   - a float column a Float, and a double column a Double;
//   - a boolean column anything: a Boolean, a number (true unless its int
//     value is 0) or text (true only for "true" in any case);
//   - a decimal column text, or a number that is exact at the column's
//     scale;
//   - every other column (string, charN, date, datetime, time, IPv4, UUID,
//     ulong) any of the text types.
//
// Anything else fails, and the record cannot be keyed: the error is KindAPI,
// with the message "Unable to calculate shard/primary key; please check data
// for unshardable values", and the reason as its cause. Text that does not
// parse as its type is keyed as zero, as it may be a placeholder for a column
// the server fills in.
func (b *RecordKeyBuilder) BuildFromShardKeyValues(values ShardKeyValues) (*RecordKey, error) {
	if !b.HasKey() {
		return nil, nil
	}
	key := NewRecordKey(b.bufferSize)
	for i, column := range b.columns {
		var value *ShardKeyValue
		if i < len(values) && values[i].Column == column.name {
			value = &values[i].Value
		} else {
			for j := range values {
				if values[j].Column == column.name {
					value = &values[j].Value
					break
				}
			}
		}
		if err := addShardValue(key, column, value); err != nil {
			return nil, unshardable(err)
		}
	}
	key.ComputeHashes()
	return key, nil
}

// unshardable reports a record whose key cannot be built because of err.
func unshardable(err error) error {
	return newErrorWithCause(KindAPI, unshardableValueMessage, err)
}

// BuildFromRecord builds the key of a record, for an ingest, as
// BuildFromShardKeyValues does with the values of its key columns: each
// value is typed as GenericRecord.GetShardKeyValues types it, a null is
// null, and a key column the record does not have is taken as null.
func (b *RecordKeyBuilder) BuildFromRecord(rec *GenericRecord) (*RecordKey, error) {
	if !b.HasKey() {
		return nil, nil
	}
	if rec == nil {
		return nil, unshardable(NewError(KindConfig, "No record given"))
	}
	values := make(ShardKeyValues, len(b.columns))
	for i, column := range b.columns {
		value, _ := rec.GetByName(column.name) // a missing column is null
		values[i] = ShardKeyColumnValue{column.name, shardKeyValueOf(value, column.columnType)}
	}
	return b.BuildFromShardKeyValues(values)
}

// BuildFromMap builds the key of a record given as a map of column name to
// Go value, for an ingest, as BuildFromShardKeyValues does. A key column the
// map does not name, or names with nil (or a nil pointer), is taken as null.
//
// Each Go value is first converted to the key value type its column takes,
// where that conversion is exact:
//   - to an Int for an int, int8 or int16 column, from any integer, or whole
//     floating point number, within the int range;
//   - to a Long for a long or timestamp column, from any integer, or whole
//     floating point number, within the long range;
//   - to a Float for a float column, from a float32, a float64 within the
//     float range (rounded to a float32, as the column stores it), or an
//     integer a float32 holds exactly;
//   - to a Double for a double column, from a float32, a float64, or an
//     integer a float64 holds exactly;
//   - to a Ulong for a ulong column, from an integer, or whole floating
//     point number, that is not negative;
//   - for a boolean column, a bool is a Boolean, and a number is true unless
//     its int value is 0.
//
// A string is text, []byte an empty string, and a ShardKeyValue or Value is
// taken as it is. Any other value keeps the key value type of its Go type
// (Int for int8, int16, int32, uint8 and uint16, and for an int or uint
// within the int range; Long for other integers; Float for float32; Double
// for float64; Boolean for bool), so that a value a conversion would
// truncate is refused, naming its Go type.
func (b *RecordKeyBuilder) BuildFromMap(m map[string]any) (*RecordKey, error) {
	if !b.HasKey() {
		return nil, nil
	}
	values := make(ShardKeyValues, len(b.columns))
	for i, column := range b.columns {
		value, err := shardKeyValueForColumn(m[column.name], column)
		if err != nil {
			return nil, unshardable(err)
		}
		values[i] = ShardKeyColumnValue{column.name, value}
	}
	return b.BuildFromShardKeyValues(values)
}

// shardKeyValueForColumn converts a Go value to the key value of column, as
// BuildFromMap describes.
func shardKeyValueForColumn(v any, column keyColumn) (ShardKeyValue, error) {
	switch x := v.(type) {
	case nil:
		return NewShardKeyNull(), nil
	case ShardKeyValue:
		return x, nil
	case *ShardKeyValue:
		if x == nil {
			return NewShardKeyNull(), nil
		}
		return *x, nil
	case Value:
		return shardKeyValueOf(x, column.columnType), nil
	case *Value:
		if x == nil {
			return NewShardKeyNull(), nil
		}
		return shardKeyValueOf(*x, column.columnType), nil
	case []byte:
		return NewShardKeyString(""), nil
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return NewShardKeyNull(), nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Bool:
		return NewShardKeyBoolean(rv.Bool()), nil
	case reflect.String:
		return NewShardKeyString(rv.String()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return integerForColumn(rv.Int(), false, rv.Kind(), column)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		u := rv.Uint()
		if u > math.MaxInt64 {
			return bigUnsignedForColumn(u, rv.Type().String(), column)
		}
		return integerForColumn(int64(u), true, rv.Kind(), column)
	case reflect.Float32:
		return floatForColumn(rv.Float(), true, column)
	case reflect.Float64:
		return floatForColumn(rv.Float(), false, column)
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return NewShardKeyString(""), nil
		}
	}
	return ShardKeyValue{}, NewError(KindConfig, fmt.Sprintf(
		"A value of Go type %T cannot be the value of key column <%s>", v, column.name))
}

// integerForColumn converts an integer of Go kind kind (unsigned if
// unsigned) to the key value of column.
func integerForColumn(v int64, unsigned bool, kind reflect.Kind, column keyColumn) (ShardKeyValue, error) {
	fitsInt := v >= math.MinInt32 && v <= math.MaxInt32
	switch column.columnType {
	case ColumnTypeInteger, ColumnTypeInt8, ColumnTypeInt16:
		if fitsInt {
			return NewShardKeyInt(int32(v)), nil
		}
	case ColumnTypeLong, ColumnTypeTimestamp:
		return NewShardKeyLong(v), nil
	case ColumnTypeFloat:
		if f := float32(v); math.Abs(float64(f)) < 0x1p63 && int64(f) == v {
			return NewShardKeyFloat(f), nil
		}
	case ColumnTypeDouble:
		if f := float64(v); f < 0x1p63 && int64(f) == v {
			return NewShardKeyDouble(f), nil
		}
	case ColumnTypeULong:
		if v >= 0 {
			return NewShardKeyUlong(strconv.FormatInt(v, 10)), nil
		}
	}
	// Otherwise the key value type of the Go type, which addShardValue
	// converts or refuses by its own rules
	switch kind {
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint8, reflect.Uint16:
		return NewShardKeyInt(int32(v)), nil
	case reflect.Int, reflect.Uint, reflect.Uintptr:
		if fitsInt {
			return NewShardKeyInt(int32(v)), nil
		}
	}
	return NewShardKeyLong(v), nil
}

// bigUnsignedForColumn converts an unsigned integer beyond the long range,
// of Go type goType, to the key value of column.
func bigUnsignedForColumn(u uint64, goType string, column keyColumn) (ShardKeyValue, error) {
	text := strconv.FormatUint(u, 10)
	switch column.columnType {
	case ColumnTypeULong:
		return NewShardKeyUlong(text), nil
	case ColumnTypeBoolean:
		// Its int value is its low 32 bits
		return NewShardKeyBoolean(int32(u) != 0), nil
	case ColumnTypeFloat:
		return NewShardKeyFloat(float32(u)), nil
	case ColumnTypeDouble:
		if f := float64(u); uint64(f) == u {
			return NewShardKeyDouble(f), nil
		}
	case ColumnTypeDecimal:
		// A number for a decimal column is read by its text
		decimal, ok := numberTextAtScale(text, column.scale)
		if !ok {
			return ShardKeyValue{}, NewError(KindConfig, "Rounding necessary")
		}
		return NewShardKeyDecimal(decimal), nil
	}
	return ShardKeyValue{}, NewError(KindConfig, keyValueConversionMessage(goType, column.goType()))
}

// floatForColumn converts a floating point number (a float32 if single) to
// the key value of column.
func floatForColumn(v float64, single bool, column keyColumn) (ShardKeyValue, error) {
	whole := v == math.Trunc(v)
	switch column.columnType {
	case ColumnTypeInteger, ColumnTypeInt8, ColumnTypeInt16:
		if whole && v >= math.MinInt32 && v <= math.MaxInt32 {
			return NewShardKeyInt(int32(v)), nil
		}
	case ColumnTypeLong, ColumnTypeTimestamp:
		if whole && v >= -0x1p63 && v < 0x1p63 {
			return NewShardKeyLong(int64(v)), nil
		}
	case ColumnTypeFloat:
		if single || math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) <= math.MaxFloat32 {
			return NewShardKeyFloat(float32(v)), nil
		}
	case ColumnTypeDouble:
		return NewShardKeyDouble(v), nil
	case ColumnTypeULong:
		if whole && v >= 0 && v < 0x1p64 {
			return NewShardKeyUlong(strconv.FormatUint(uint64(v), 10)), nil
		}
	}
	if single {
		return NewShardKeyFloat(float32(v)), nil
	}
	return NewShardKeyDouble(v), nil
}

// BuildFromStrings builds the key of the given key values, one per key
// column in key order, each given as text, for a lookup: Build, with each
// value first read as its column's type. An int, int8, int16, long,
// timestamp, float or double value must parse as one, or it fails with
// "Failed to parse '<v>' as <type>: <reason>" (KindConfig); a boolean is true
// for "true" in any case and for an integer that is not 0 in its low 32 bits;
// any other column's value is used as text. It returns nil, nil when the type
// has no key.
func (b *RecordKeyBuilder) BuildFromStrings(values []string) (*RecordKey, error) {
	if !b.HasKey() {
		return nil, nil
	}
	if len(values) != len(b.columns) {
		return nil, NewError(KindConfig, "Incorrect number of key values specified.")
	}
	typed := make([]ShardKeyValue, len(values))
	for i, column := range b.columns {
		value, err := parseShardValue(column, values[i])
		if err != nil {
			return nil, err
		}
		typed[i] = value
	}
	return b.Build(typed)
}

// parseShardValue reads a key value from its text as a value of column's
// type, as BuildFromStrings describes.
func parseShardValue(column keyColumn, text string) (ShardKeyValue, error) {
	bad := func(typeName string, err error) (ShardKeyValue, error) {
		reason := err
		var numErr *strconv.NumError
		if errors.As(err, &numErr) {
			reason = numErr.Err
		}
		return ShardKeyValue{}, NewError(KindConfig, fmt.Sprintf("Failed to parse '%s' as %s: %v", text, typeName, reason))
	}
	switch column.columnType {
	case ColumnTypeInteger:
		v, err := strconv.ParseInt(text, 10, 32)
		if err != nil {
			return bad("int", err)
		}
		return NewShardKeyInt(int32(v)), nil
	case ColumnTypeInt8:
		v, err := strconv.ParseInt(text, 10, 8)
		if err != nil {
			return bad("int8", err)
		}
		return NewShardKeyInt8(int8(v)), nil
	case ColumnTypeInt16:
		v, err := strconv.ParseInt(text, 10, 16)
		if err != nil {
			return bad("int16", err)
		}
		return NewShardKeyInt16(int16(v)), nil
	case ColumnTypeLong:
		v, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return bad("long", err)
		}
		return NewShardKeyLong(v), nil
	case ColumnTypeTimestamp:
		v, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return bad("timestamp", err)
		}
		return NewShardKeyTimestamp(v), nil
	case ColumnTypeFloat:
		v, err := strconv.ParseFloat(text, 32)
		if err != nil {
			return bad("float", err)
		}
		return NewShardKeyFloat(float32(v)), nil
	case ColumnTypeDouble:
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return bad("double", err)
		}
		return NewShardKeyDouble(v), nil
	case ColumnTypeBoolean:
		return NewShardKeyBoolean(parseBooleanText(text)), nil
	case ColumnTypeDateTime:
		return NewShardKeyDateTime(text), nil
	case ColumnTypeDate:
		return NewShardKeyDate(text), nil
	case ColumnTypeTime:
		return NewShardKeyTime(text), nil
	case ColumnTypeIPv4:
		return NewShardKeyIPv4(text), nil
	case ColumnTypeUUID:
		return NewShardKeyUUID(text), nil
	case ColumnTypeULong:
		return NewShardKeyUlong(text), nil
	case ColumnTypeDecimal:
		return NewShardKeyDecimal(text), nil
	}
	return NewShardKeyString(text), nil
}

// parseBooleanText converts the text form of a boolean key value as
// keyBooleanValue converts a value: text that is an integer stands for that
// number (a boolean column's Avro type is int), and is true unless its int
// value (its low 32 bits) is 0; any other text is true only for "true" in
// any case, so "yes" is false.
func parseBooleanText(text string) bool {
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return int32(n) != 0
	}
	return equalFoldSimple(text, "true")
}

// BuildExpression builds the filter expression that looks up the records of
// the given key values, one per key column in key order. It returns "" when
// the type has no key.
//
//   - The number of values must equal the number of key columns:
//     "Incorrect number of key values specified: need <N>, got <M>"
//     (KindConfig).
//   - Terms are "<column> = <value>", joined by " and "; a null value is
//     "is_null(<column>)".
//   - The text columns (charN, date, datetime, decimal, IPv4, string, time,
//     UUID) take text, written in double quotes with each double quote in it
//     doubled.
//   - A ulong column takes any value, written as its text, provided that is
//     the text of an unsigned long; otherwise it fails with
//     "Unable to parse string value '<text>' as an unsigned long while
//     building expression" (KindAPI).
//   - An int, int8 or int16 column takes an Int, Int8 or Int16 (not range
//     checked), a long or timestamp column a Long or Timestamp, a float
//     column a Float and a double column a Double. An integer is written in
//     decimal, and a Float or Double always with a fraction, and in E
//     notation below 10^-3 and from 10^7 on (1.0, 1.0E10).
//   - A boolean column takes anything: a Boolean as 1 or 0, a number as 1
//     unless its int value is 0, and text as 1.
//
// A value of another type fails (KindConfig), naming its Go type, so a key
// value cannot widen the filter. Column names are written as they are, not
// quoted.
func (b *RecordKeyBuilder) BuildExpression(values []ShardKeyValue) (string, error) {
	if !b.HasKey() {
		return "", nil
	}
	if len(values) != len(b.columns) {
		return "", NewError(KindConfig, fmt.Sprintf("Incorrect number of key values specified: need <%d>, got <%d>",
			len(b.columns), len(values)))
	}

	var result strings.Builder
	for i, column := range b.columns {
		if i > 0 {
			result.WriteString(" and ")
		}
		value := &values[i]
		if value.IsNull() {
			result.WriteString("is_null(")
			result.WriteString(column.name)
			result.WriteString(")")
			continue
		}
		result.WriteString(column.name)
		result.WriteString(" = ")

		switch {
		case column.isTextKey():
			text, ok := value.text()
			if !ok {
				return "", castError(value, "string")
			}
			result.WriteString(`"`)
			result.WriteString(strings.ReplaceAll(text, `"`, `""`))
			result.WriteString(`"`)
		case column.columnType == ColumnTypeULong:
			// An API error here, not a configuration error
			text := value.keyText()
			if !isUnsignedLong(text) {
				return "", NewError(KindAPI, fmt.Sprintf(
					"Unable to parse string value '%s' as an unsigned long while building expression", text))
			}
			// For querying, unsigned long values are numbers, not strings
			result.WriteString(text)
		case column.columnType == ColumnTypeDouble:
			if value.Type != ShardKeyDouble {
				return "", castError(value, "float64")
			}
			result.WriteString(formatDouble(value.DoubleVal))
		case column.columnType == ColumnTypeFloat:
			if value.Type != ShardKeyFloat {
				return "", castError(value, "float32")
			}
			result.WriteString(formatFloat(value.FloatVal))
		case column.columnType == ColumnTypeBoolean:
			truth := true // anything else, text included, is true
			switch value.Type {
			case ShardKeyBoolean, ShardKeyInt, ShardKeyInt8, ShardKeyInt16, ShardKeyLong, ShardKeyTimestamp,
				ShardKeyFloat, ShardKeyDouble:
				truth = keyBooleanValue(value)
			}
			if truth {
				result.WriteString("1")
			} else {
				result.WriteString("0")
			}
		case column.columnType == ColumnTypeInteger || column.columnType == ColumnTypeInt8 ||
			column.columnType == ColumnTypeInt16:
			switch value.Type {
			case ShardKeyInt, ShardKeyInt8, ShardKeyInt16:
				result.WriteString(value.keyText())
			default:
				return "", castError(value, "int32")
			}
		case column.columnType == ColumnTypeLong || column.columnType == ColumnTypeTimestamp:
			if value.Type != ShardKeyLong && value.Type != ShardKeyTimestamp {
				return "", castError(value, "int64")
			}
			result.WriteString(value.keyText())
		default:
			// The builder admits no other type; see newKeyColumn
			return "", NewError(KindConfig, fmt.Sprintf("Cannot use column <%s> as a key; type/property <%s>",
				column.name, column.columnType))
		}
	}
	return result.String(), nil
}
