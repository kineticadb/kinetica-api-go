package kinetica

// The conversion of an INSERT statement's values to the values of a
// record's columns.

import "fmt"

// ParseSQLValue converts value, one of a ParsedInsert's values, to the value
// of column in a record. It reads the value with ParseSQLLiteral and
// converts it with SQLLiteral.Value.
func ParseSQLValue(value string, column *Column) (Value, error) {
	return ParseSQLLiteral(value).Value(column)
}

// Value converts the literal to the value of column in a record, by the
// column's base type:
//
//   - NULL is null, whatever the column;
//   - an int, long, float or double column (int8, int16, boolean and
//     timestamp included) reads the text as a decimal number of its type, and
//     true or false, in any case, quoted or not, as 1 or 0;
//   - a string column (date, time, decimal, charN, JSON, WKT and the other
//     string sub-types included) takes the text as it is;
//   - a bytes column (vector and WKB included) takes the bytes an even number
//     of hexadecimal digits spells, or else the text's own bytes.
//
// A number that does not parse is a Parse error. A string or bytes column
// takes true and false as text, and an int, long, float or double column as
// 1 or 0 of its own type.
func (l SQLLiteral) Value(column *Column) (Value, error) {
	if l.Null {
		return NullValue(), nil
	}
	baseType := column.BaseType()
	if truth, ok := l.Bool(); ok && baseType != BaseTypeString && baseType != BaseTypeBytes {
		number := int32(0)
		if truth {
			number = 1
		}
		switch baseType {
		case BaseTypeInteger:
			return IntValue(number), nil
		case BaseTypeLong:
			return LongValue(int64(number)), nil
		case BaseTypeFloat:
			return FloatValue(float32(number)), nil
		case BaseTypeDouble:
			return DoubleValue(float64(number)), nil
		}
	}
	var (
		value Value
		err   error
	)
	switch baseType {
	case BaseTypeInteger:
		var v int32
		v, err = l.Int32()
		value = IntValue(v)
	case BaseTypeLong:
		var v int64
		v, err = l.Int64()
		value = LongValue(v)
	case BaseTypeFloat:
		var v float32
		v, err = l.Float32()
		value = FloatValue(v)
	case BaseTypeDouble:
		var v float64
		v, err = l.Float64()
		value = DoubleValue(v)
	case BaseTypeString:
		value = StringValue(l.Text)
	case BaseTypeBytes:
		value = BytesValue(l.Bytes())
	default:
		err = newSQLParseError(fmt.Sprintf("Column %s has the unknown base type %v", column.Name(), baseType), nil)
	}
	if err != nil {
		return NullValue(), err
	}
	return value, nil
}
