package kinetica

// The type of a record: its columns, each with a base (Avro) type, a
// Kinetica sub-type and properties.

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// ColumnBaseType is the Avro type of a column's values.
type ColumnBaseType uint8

const (
	// BaseTypeInteger is a 32-bit integer, Avro int.
	BaseTypeInteger ColumnBaseType = iota
	// BaseTypeLong is a 64-bit integer, Avro long.
	BaseTypeLong
	// BaseTypeFloat is a 32-bit floating point number, Avro float.
	BaseTypeFloat
	// BaseTypeDouble is a 64-bit floating point number, Avro double.
	BaseTypeDouble
	// BaseTypeString is a string, Avro string.
	BaseTypeString
	// BaseTypeBytes is a byte sequence, Avro bytes.
	BaseTypeBytes
)

var baseTypeAvroNames = [...]string{"int", "long", "float", "double", "string", "bytes"}
var baseTypeNames = [...]string{"INTEGER", "LONG", "FLOAT", "DOUBLE", "STRING", "BYTES"}

// AvroType returns the base type's Avro type name: "int", "long", "float",
// "double", "string" or "bytes".
func (b ColumnBaseType) AvroType() string {
	if int(b) < len(baseTypeAvroNames) {
		return baseTypeAvroNames[b]
	}
	return ""
}

// String returns the name of the base type, such as "INTEGER".
func (b ColumnBaseType) String() string {
	if int(b) < len(baseTypeNames) {
		return baseTypeNames[b]
	}
	return "ColumnBaseType(" + strconv.Itoa(int(b)) + ")"
}

// baseTypeOfAvro returns the base type of an Avro type name, if it is one of
// the six a column may have.
func baseTypeOfAvro(name string) (ColumnBaseType, bool) {
	for i, avroName := range baseTypeAvroNames {
		if name == avroName {
			return ColumnBaseType(i), true
		}
	}
	return 0, false
}

// ColumnType is the Kinetica type of a column, its base type refined by its
// properties.
type ColumnType uint8

const (
	// ColumnTypeInteger is an int column with no sub-type.
	ColumnTypeInteger ColumnType = iota
	// ColumnTypeLong is a long column with no sub-type.
	ColumnTypeLong
	// ColumnTypeFloat is a float column.
	ColumnTypeFloat
	// ColumnTypeDouble is a double column.
	ColumnTypeDouble
	// ColumnTypeString is a string column with no sub-type.
	ColumnTypeString
	// ColumnTypeBytes is a bytes column with no sub-type.
	ColumnTypeBytes
	// ColumnTypeBoolean is an int column with the boolean property.
	ColumnTypeBoolean
	// ColumnTypeInt8 is an int column with the int8 property.
	ColumnTypeInt8
	// ColumnTypeInt16 is an int column with the int16 property.
	ColumnTypeInt16
	// ColumnTypeTimestamp is a long column with the timestamp property.
	ColumnTypeTimestamp
	// ColumnTypeArray is a string column with an array(...) property.
	ColumnTypeArray
	// ColumnTypeDate is a string column with the date property.
	ColumnTypeDate
	// ColumnTypeDateTime is a string column with the datetime property.
	ColumnTypeDateTime
	// ColumnTypeTime is a string column with the time property.
	ColumnTypeTime
	// ColumnTypeDecimal is a string column with a decimal or decimal(P,S)
	// property.
	ColumnTypeDecimal
	// ColumnTypeChar1 is a string column with the char1 property.
	ColumnTypeChar1
	// ColumnTypeChar2 is a string column with the char2 property.
	ColumnTypeChar2
	// ColumnTypeChar4 is a string column with the char4 property.
	ColumnTypeChar4
	// ColumnTypeChar8 is a string column with the char8 property.
	ColumnTypeChar8
	// ColumnTypeChar16 is a string column with the char16 property.
	ColumnTypeChar16
	// ColumnTypeChar32 is a string column with the char32 property.
	ColumnTypeChar32
	// ColumnTypeChar64 is a string column with the char64 property.
	ColumnTypeChar64
	// ColumnTypeChar128 is a string column with the char128 property.
	ColumnTypeChar128
	// ColumnTypeChar256 is a string column with the char256 property.
	ColumnTypeChar256
	// ColumnTypeIPv4 is a string column with the ipv4 property.
	ColumnTypeIPv4
	// ColumnTypeJSON is a string column with the json property.
	ColumnTypeJSON
	// ColumnTypeULong is a string column with the ulong property.
	ColumnTypeULong
	// ColumnTypeUUID is a string column with the uuid property.
	ColumnTypeUUID
	// ColumnTypeWKT is a string column with the wkt property.
	ColumnTypeWKT
	// ColumnTypeVector is a bytes column with a vector(...) property.
	ColumnTypeVector
	// ColumnTypeWKB is a bytes column with the wkt property.
	ColumnTypeWKB
)

// columnTypeInfo is what the client knows of a column type: its name, its
// base type, and the property that gives a column of its base type
// this type ("" for a base type itself, or one whose property takes
// parameters a caller must give).
var columnTypeInfo = [...]struct {
	name     string
	base     ColumnBaseType
	property string
}{
	ColumnTypeInteger:   {"INTEGER", BaseTypeInteger, ""},
	ColumnTypeLong:      {"LONG", BaseTypeLong, ""},
	ColumnTypeFloat:     {"FLOAT", BaseTypeFloat, ""},
	ColumnTypeDouble:    {"DOUBLE", BaseTypeDouble, ""},
	ColumnTypeString:    {"STRING", BaseTypeString, ""},
	ColumnTypeBytes:     {"BYTES", BaseTypeBytes, ""},
	ColumnTypeBoolean:   {"BOOLEAN", BaseTypeInteger, "boolean"},
	ColumnTypeInt8:      {"INT8", BaseTypeInteger, "int8"},
	ColumnTypeInt16:     {"INT16", BaseTypeInteger, "int16"},
	ColumnTypeTimestamp: {"TIMESTAMP", BaseTypeLong, "timestamp"},
	ColumnTypeArray:     {"ARRAY", BaseTypeString, ""},
	ColumnTypeDate:      {"DATE", BaseTypeString, "date"},
	ColumnTypeDateTime:  {"DATETIME", BaseTypeString, "datetime"},
	ColumnTypeTime:      {"TIME", BaseTypeString, "time"},
	ColumnTypeDecimal:   {"DECIMAL", BaseTypeString, "decimal"},
	ColumnTypeChar1:     {"CHAR1", BaseTypeString, "char1"},
	ColumnTypeChar2:     {"CHAR2", BaseTypeString, "char2"},
	ColumnTypeChar4:     {"CHAR4", BaseTypeString, "char4"},
	ColumnTypeChar8:     {"CHAR8", BaseTypeString, "char8"},
	ColumnTypeChar16:    {"CHAR16", BaseTypeString, "char16"},
	ColumnTypeChar32:    {"CHAR32", BaseTypeString, "char32"},
	ColumnTypeChar64:    {"CHAR64", BaseTypeString, "char64"},
	ColumnTypeChar128:   {"CHAR128", BaseTypeString, "char128"},
	ColumnTypeChar256:   {"CHAR256", BaseTypeString, "char256"},
	ColumnTypeIPv4:      {"IPV4", BaseTypeString, "ipv4"},
	ColumnTypeJSON:      {"JSON", BaseTypeString, "json"},
	ColumnTypeULong:     {"ULONG", BaseTypeString, "ulong"},
	ColumnTypeUUID:      {"UUID", BaseTypeString, "uuid"},
	ColumnTypeWKT:       {"WKT", BaseTypeString, "wkt"},
	ColumnTypeVector:    {"VECTOR", BaseTypeBytes, ""},
	ColumnTypeWKB:       {"WKB", BaseTypeBytes, "wkt"},
}

// BaseType returns the base type of a column of this type.
func (t ColumnType) BaseType() ColumnBaseType {
	if int(t) < len(columnTypeInfo) {
		return columnTypeInfo[t].base
	}
	return BaseTypeString
}

// String returns the name of the column type, such as "CHAR16" or
// "DATETIME".
func (t ColumnType) String() string {
	if int(t) < len(columnTypeInfo) {
		return columnTypeInfo[t].name
	}
	return "ColumnType(" + strconv.Itoa(int(t)) + ")"
}

// columnTypesByPrecedence are the sub-type properties in the order they are
// checked for: the first a column has decides its type, whatever order its
// properties are in.
var columnTypesByPrecedence = [...]struct {
	property   string
	columnType ColumnType
}{
	{"boolean", ColumnTypeBoolean},
	{"int8", ColumnTypeInt8},
	{"int16", ColumnTypeInt16},
	{"timestamp", ColumnTypeTimestamp},
	{"date", ColumnTypeDate},
	{"time", ColumnTypeTime},
	{"datetime", ColumnTypeDateTime},
	{"char1", ColumnTypeChar1},
	{"char2", ColumnTypeChar2},
	{"char4", ColumnTypeChar4},
	{"char8", ColumnTypeChar8},
	{"char16", ColumnTypeChar16},
	{"char32", ColumnTypeChar32},
	{"char64", ColumnTypeChar64},
	{"char128", ColumnTypeChar128},
	{"char256", ColumnTypeChar256},
	{"ipv4", ColumnTypeIPv4},
	{"json", ColumnTypeJSON},
	{"ulong", ColumnTypeULong},
	{"uuid", ColumnTypeUUID},
}

// baseColumnTypes are the column types of the base types, by base type.
var baseColumnTypes = [...]ColumnType{
	ColumnTypeInteger, ColumnTypeLong, ColumnTypeFloat, ColumnTypeDouble, ColumnTypeString, ColumnTypeBytes,
}

// resolveColumnType resolves a column's type from its base type and
// properties: the first sub-type property in the order of
// columnTypesByPrecedence; else wkt, giving WKT on a string column and
// WKB on a bytes one; else the first property starting array, vector or
// decimal. It also returns that decimal property, if one decided the type.
// Nothing checks that the sub-type fits the base type.
func resolveColumnType(base ColumnBaseType, properties []string) (ColumnType, string) {
	for _, candidate := range columnTypesByPrecedence {
		if slices.Contains(properties, candidate.property) {
			return candidate.columnType, ""
		}
	}
	baseType := baseColumnTypes[base]
	if slices.Contains(properties, "wkt") {
		switch base {
		case BaseTypeString:
			return ColumnTypeWKT, ""
		case BaseTypeBytes:
			return ColumnTypeWKB, ""
		}
		return baseType, ""
	}
	for _, property := range properties {
		switch {
		case strings.HasPrefix(property, "array"):
			return ColumnTypeArray, ""
		case strings.HasPrefix(property, "vector"):
			return ColumnTypeVector, ""
		case strings.HasPrefix(property, "decimal"):
			return ColumnTypeDecimal, property
		}
	}
	return baseType, ""
}

// The decimal defaults and limits.
const (
	// DefaultDecimalPrecision is the precision of a decimal column whose
	// property gives none.
	DefaultDecimalPrecision = 18
	// DefaultDecimalScale is the scale of a decimal column whose property
	// gives none.
	DefaultDecimalScale = 4
	// Decimal8MaxPrecision is the largest precision of a decimal stored in 8
	// bytes.
	Decimal8MaxPrecision = 18
	// DefaultDecimalMin is the smallest value of a decimal column of the
	// default precision and scale, math.MinInt64 × 10^-4.
	DefaultDecimalMin = "-922337203685477.5808"
	// DefaultDecimalMax is the largest value of a decimal column of the
	// default precision and scale, math.MaxInt64 × 10^-4.
	DefaultDecimalMax = "922337203685477.5807"
)

// decimalPattern matches a decimal(P,S) property, P and S each one or more
// ASCII digits.
var decimalPattern = regexp.MustCompile(`^decimal\(([0-9]+),([0-9]+)\)$`)

// decimalInfo reads the precision and scale of a decimal column's property:
// decimal(P,S) in any case, else the defaults. A number beyond the range of
// a 32-bit integer fails ("For input string: ...").
func decimalInfo(property string) (int, int, error) {
	match := decimalPattern.FindStringSubmatch(strings.ToLower(property))
	if match == nil {
		return DefaultDecimalPrecision, DefaultDecimalScale, nil
	}
	precision, err := strconv.ParseInt(match[1], 10, 32)
	if err != nil {
		return 0, 0, NewError(KindConfig, fmt.Sprintf("For input string: %q", match[1]))
	}
	scale, err := strconv.ParseInt(match[2], 10, 32)
	if err != nil {
		return 0, 0, NewError(KindConfig, fmt.Sprintf("For input string: %q", match[2]))
	}
	return int(precision), int(scale), nil
}

// Column is the immutable metadata of one column of a Type. Make one with
// NewColumn or NewColumnFromBaseType.
type Column struct {
	name       string
	baseType   ColumnBaseType
	columnType ColumnType
	properties []string
	nullable   bool
	precision  int
	scale      int
}

// NewColumn returns a column of the given type and properties, of the type's
// base type.
//
// The property that gives a column its type (char16 for ColumnTypeChar16,
// timestamp for ColumnTypeTimestamp, ...) is added when it is not among
// properties, so that the server makes the column of that type; a decimal
// column with no decimal property gets the bare "decimal". An array or
// vector column needs its array(...) or vector(...) property given. The
// properties must not give the column another type.
//
// The name must not be empty, nor any property.
func NewColumn(name string, columnType ColumnType, properties ...string) (*Column, error) {
	if int(columnType) >= len(columnTypeInfo) {
		return nil, NewError(KindConfig, fmt.Sprintf("Column %s has an unknown type %s.", name, columnType))
	}
	props := slices.Clone(properties)
	switch columnType {
	case ColumnTypeArray, ColumnTypeVector:
		prefix := strings.ToLower(columnType.String())
		if !slices.ContainsFunc(props, func(p string) bool { return strings.HasPrefix(p, prefix) }) {
			return nil, NewError(KindConfig, fmt.Sprintf("Column %s of type %s needs its %s(...) property.",
				name, columnType, prefix))
		}
	case ColumnTypeDecimal:
		if !slices.ContainsFunc(props, func(p string) bool { return strings.HasPrefix(p, "decimal") }) {
			props = append(props, "decimal")
		}
	default:
		if property := columnTypeInfo[columnType].property; property != "" && !slices.Contains(props, property) {
			props = append(props, property)
		}
	}
	column, err := newColumn(name, columnType.BaseType(), props)
	if err != nil {
		return nil, err
	}
	if column.columnType != columnType {
		return nil, NewError(KindConfig, fmt.Sprintf("Column %s has properties of type %s, not %s.",
			name, column.columnType, columnType))
	}
	return column, nil
}

// NewColumnFromBaseType returns a column of the given base type, its type
// resolved from its properties. The name must not be empty, nor any
// property. A base type that is not one of the six fails, naming them by
// their Avro names.
func NewColumnFromBaseType(name string, baseType ColumnBaseType, properties ...string) (*Column, error) {
	if int(baseType) >= len(baseTypeAvroNames) {
		return nil, NewError(KindConfig, fmt.Sprintf(
			"Column %s must be of type bytes, double, float, int, long or string.", name))
	}
	return newColumn(name, baseType, slices.Clone(properties))
}

// newColumn makes a column over properties the column may keep: the name
// and every property must not be empty, and the properties decide the
// column's type.
func newColumn(name string, baseType ColumnBaseType, properties []string) (*Column, error) {
	if name == "" {
		return nil, NewError(KindConfig, "Name must not be empty.")
	}
	column := &Column{name: name, baseType: baseType, properties: properties}
	for _, property := range properties {
		if property == "" {
			return nil, NewError(KindConfig, "Properties must not be empty.")
		}
		if property == "nullable" {
			column.nullable = true
		}
	}
	var decimalProperty string
	column.columnType, decimalProperty = resolveColumnType(baseType, properties)
	if column.columnType == ColumnTypeDecimal {
		var err error
		if column.precision, column.scale, err = decimalInfo(decimalProperty); err != nil {
			return nil, err
		}
	}
	return column, nil
}

// Name returns the column's name.
func (c *Column) Name() string { return c.name }

// BaseType returns the column's base (Avro) type.
func (c *Column) BaseType() ColumnBaseType { return c.baseType }

// ColumnType returns the column's type.
func (c *Column) ColumnType() ColumnType { return c.columnType }

// Properties returns a copy of the column's properties.
func (c *Column) Properties() []string { return slices.Clone(c.properties) }

// HasProperty reports whether the column has the property.
func (c *Column) HasProperty(property string) bool { return slices.Contains(c.properties, property) }

// IsNullable reports whether the column has the nullable property.
func (c *Column) IsNullable() bool { return c.nullable }

// IsPrimaryKey reports whether the column has the primary_key property.
func (c *Column) IsPrimaryKey() bool { return c.HasProperty("primary_key") }

// IsShardKey reports whether the column has the shard_key property.
func (c *Column) IsShardKey() bool { return c.HasProperty("shard_key") }

// DecimalPrecision returns the precision of a decimal column, from its
// decimal(P,S) property or else DefaultDecimalPrecision, and 0 for any
// other column.
func (c *Column) DecimalPrecision() int { return c.precision }

// DecimalScale returns the scale of a decimal column, from its decimal(P,S)
// property or else DefaultDecimalScale, and 0 for any other column.
func (c *Column) DecimalScale() int { return c.scale }

// IsDecimal reports whether the column is a decimal column.
func (c *Column) IsDecimal() bool { return c.columnType == ColumnTypeDecimal }

// IsVector reports whether the column has a property starting "vector".
func (c *Column) IsVector() bool {
	return slices.ContainsFunc(c.properties, func(p string) bool { return strings.HasPrefix(p, "vector") })
}

// VectorDimensions returns the dimensions of a vector column, the number
// between the parentheses of its first property starting "vector", and -1
// for a column with no such property, or one without parentheses. A
// property whose number cannot be read gives -1 too.
func (c *Column) VectorDimensions() int {
	for _, p := range c.properties {
		if !strings.HasPrefix(p, "vector") {
			continue
		}
		open, closing := strings.Index(p, "("), strings.LastIndex(p, ")")
		if open < 0 || closing <= open {
			return -1
		}
		dimensions, err := strconv.ParseInt(p[open+1:closing], 10, 32)
		if err != nil {
			return -1
		}
		return int(dimensions)
	}
	return -1
}

// IsArray reports whether the column has a property starting "array".
func (c *Column) IsArray() bool {
	return slices.ContainsFunc(c.properties, func(p string) bool { return strings.HasPrefix(p, "array") })
}

// ArrayType returns the type of an array column's items, read from the
// first property starting "array" that has parentheses: the text up to a
// comma or the closing parenthesis, in lower case, starting "int"
// (ColumnTypeInteger) or "bool" (ColumnTypeBoolean), or one of long, float,
// double, string, ulong and bytes. isArray is false for a column with no
// such property; another item type fails with "Unknown array type: <type>".
func (c *Column) ArrayType() (itemType ColumnType, isArray bool, err error) {
	for _, p := range c.properties {
		if !strings.HasPrefix(p, "array") {
			continue
		}
		open, closing := strings.Index(p, "("), strings.LastIndex(p, ")")
		if open < 0 || closing <= open {
			continue
		}
		if comma := strings.Index(p[open:], ","); comma > 0 && open+comma < closing {
			closing = open + comma
		}
		subType := strings.ToLower(p[open+1 : closing])
		switch {
		case strings.HasPrefix(subType, "int"):
			return ColumnTypeInteger, true, nil
		case strings.HasPrefix(subType, "bool"):
			return ColumnTypeBoolean, true, nil
		}
		switch subType {
		case "long":
			return ColumnTypeLong, true, nil
		case "float":
			return ColumnTypeFloat, true, nil
		case "double":
			return ColumnTypeDouble, true, nil
		case "string":
			return ColumnTypeString, true, nil
		case "ulong":
			return ColumnTypeULong, true, nil
		case "bytes":
			return ColumnTypeBytes, true, nil
		}
		return 0, true, NewError(KindAPI, "Unknown array type: "+subType)
	}
	return 0, false, nil
}

// HasDefault reports whether the column has a default: a property
// default(...), init_with_now or init_with_uuid.
func (c *Column) HasDefault() bool {
	_, ok := c.Default()
	return ok
}

// Default returns the column's default expression, from its first property
// that gives one: the text between the parentheses of default(...), NOW()
// for init_with_now, NEW_UUID() for init_with_uuid; and false if it has
// none.
func (c *Column) Default() (string, bool) {
	for _, p := range c.properties {
		switch {
		case strings.HasPrefix(p, "default(") && strings.HasSuffix(p, ")"):
			return p[len("default(") : len(p)-1], true
		case p == "init_with_now":
			return "NOW()", true
		case p == "init_with_uuid":
			return "NEW_UUID()", true
		}
	}
	return "", false
}

// String describes the column, naming the Go type of its values:
// {"name":"id","type":"int32","properties":["primary_key"]}, the name and
// the properties written as appendAvroString writes a string.
func (c *Column) String() string {
	var b []byte
	b = append(b, `{"name":`...)
	b = appendAvroString(b, c.name)
	b = append(b, `,"type":"`...)
	b = append(b, baseTypeGoNames[c.baseType]...)
	b = append(b, `","properties":[`...)
	for i, property := range c.properties {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendAvroString(b, property)
	}
	return string(append(b, "]}"...))
}

// Equal reports whether two columns have the same name, base type and
// properties, in the same order. Two nil columns are equal.
func (c *Column) Equal(other *Column) bool {
	if c == nil || other == nil {
		return c == other
	}
	return c.name == other.name && c.baseType == other.baseType && slices.Equal(c.properties, other.properties)
}

// baseTypeGoNames are the Go types of the base types' values, as %T writes
// them for Value.Interface.
var baseTypeGoNames = [...]string{"int32", "int64", "float32", "float64", "string", "[]uint8"}

// recordName is the name of a type's Avro record.
const recordName = "type_name"

// Type is the immutable metadata of a record type: its label and columns. It
// is safe for concurrent use. Make one with NewType, NewTypeBuilder,
// NewTypeFromSchema, NewTypeFromTable, NewTypeFromTypeID,
// NewTypeFromDynamicSchema or NewTypeFromStruct.
type Type struct {
	label             string
	columns           []*Column
	columnIndices     map[string]int
	shardKeyIndices   []int
	primaryKeyIndices []int
	// fieldNames are the Avro field names of the columns, made Avro-safe
	// and unique.
	fieldNames   []string
	schemaString string
	typeID       string
}

// NewType returns a type of the given label and columns: at least one
// column, no two with the same name.
func NewType(label string, columns ...*Column) (*Type, error) {
	if len(columns) == 0 {
		return nil, NewError(KindConfig, "At least one column must be specified.")
	}
	t := &Type{
		label:         label,
		columns:       slices.Clone(columns),
		columnIndices: make(map[string]int, len(columns)),
	}
	for i, column := range t.columns {
		if column == nil {
			return nil, NewError(KindConfig, fmt.Sprintf("Column %d must not be nil.", i))
		}
		if _, duplicate := t.columnIndices[column.name]; duplicate {
			return nil, NewError(KindConfig, fmt.Sprintf("Duplicate column name %s specified.", column.name))
		}
		t.columnIndices[column.name] = i
		if column.IsShardKey() {
			t.shardKeyIndices = append(t.shardKeyIndices, i)
		}
		if column.IsPrimaryKey() {
			t.primaryKeyIndices = append(t.primaryKeyIndices, i)
		}
	}
	t.createSchema()
	return t, nil
}

// createSchema builds the type's Avro schema: a record named type_name,
// with one field per column in order. A field is named after its column
// with every character other than a letter, an underscore or a digit (not
// first) replaced by "_", one per UTF-16 unit, and with _2, _3, ... added
// where that would clash with another column or field. A nullable column's
// type is the union of its type and null.
func (t *Type) createSchema() {
	t.fieldNames = make([]string, len(t.columns))
	taken := make(map[string]bool, len(t.columns))
	var b strings.Builder
	b.WriteString(`{"type":"record","name":"` + recordName + `","fields":[`)
	for i, column := range t.columns {
		var sanitized strings.Builder
		for j, r := range []rune(column.name) {
			keep := (j > 0 && r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
			if keep {
				sanitized.WriteRune(r)
			} else {
				sanitized.WriteString(strings.Repeat("_", utf16.RuneLen(r)))
			}
		}
		fieldName := sanitized.String()
		for n := 2; ; n++ {
			index, isColumn := t.columnIndices[fieldName]
			if (!isColumn || index == i) && !taken[fieldName] {
				break
			}
			fieldName = sanitized.String() + "_" + strconv.Itoa(n)
		}
		t.fieldNames[i] = fieldName
		taken[fieldName] = true

		if i > 0 {
			b.WriteByte(',')
		}
		// A field name is letters, digits and underscores, so needs no
		// escaping
		b.WriteString(`{"name":"` + fieldName + `","type":`)
		b.WriteString(avroFieldType(column))
		b.WriteByte('}')
	}
	b.WriteString("]}")
	t.schemaString = b.String()
}

// avroFieldType is a column's Avro type in a schema: "int", or
// ["int","null"] for a nullable column.
func avroFieldType(column *Column) string {
	avroType := column.baseType.AvroType()
	if column.nullable {
		return `["` + avroType + `","null"]`
	}
	return `"` + avroType + `"`
}

// NewTypeFromSchema returns the type of a type schema and its column
// properties.
//
// The schema must be an Avro record, each field of type bytes, double,
// float, int, long or string, or a union of one of them followed by null,
// which makes the column nullable (and gives it the nullable property). A
// column's properties are properties[name].
func NewTypeFromSchema(label, typeSchema string, properties map[string][]string) (*Type, error) {
	invalid := func(message string) error { return NewError(KindConfig, message) }

	// Read as Jackson reads a JSON tree: the first JSON value, whatever
	// follows it; no value at all is a missing node
	root, _, _, err := readJacksonTree(typeSchema, false)
	if err != nil {
		return nil, invalid("Schema is invalid.")
	}
	object, _ := root.(map[string]any)
	if rootType, _ := object["type"].(string); rootType != "record" {
		return nil, invalid("Schema must be of type record.")
	}
	fields, _ := object["fields"].([]any)
	if len(fields) == 0 {
		return nil, invalid("Schema has no fields.")
	}

	columns := make([]*Column, 0, len(fields))
	names := make(map[string]bool, len(fields))
	for _, f := range fields {
		field, ok := f.(map[string]any)
		if !ok {
			return nil, invalid("Schema has invalid field.")
		}
		name, ok := field["name"].(string)
		if !ok {
			return nil, invalid("Schema has unnamed field.")
		}
		if names[name] {
			return nil, invalid(fmt.Sprintf("Duplicate field name %s.", name))
		}
		names[name] = true
		fieldType, ok := field["type"]
		if !ok {
			return nil, invalid(fmt.Sprintf("Field %s has no type.", name))
		}

		// A type name, or a union of one followed by "null"
		var typeName string
		nullable := false
		switch t := fieldType.(type) {
		case string:
			typeName = t
		case []any:
			for _, member := range t {
				memberName, isString := member.(string)
				switch {
				case isString && typeName != "" && memberName == "null":
					nullable = true
				case isString && typeName == "":
					typeName = memberName
				default:
					return nil, invalid(fmt.Sprintf("Field %s has invalid type.", name))
				}
			}
			if typeName == "" {
				return nil, invalid(fmt.Sprintf("Field %s has invalid type.", name))
			}
		default:
			return nil, invalid(fmt.Sprintf("Field %s has invalid type.", name))
		}

		baseType, ok := baseTypeOfAvro(typeName)
		if !ok {
			return nil, invalid(fmt.Sprintf("Field %s must be of type bytes, double, float, int, long or string.", name))
		}
		columnProperties := slices.Clone(properties[name])
		if nullable && !slices.Contains(columnProperties, "nullable") {
			columnProperties = append(columnProperties, "nullable")
		}
		column, err := newColumn(name, baseType, columnProperties)
		if err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	return NewType(label, columns...)
}

// NewTypeFromTable returns the type of an existing table: the table must
// exist and hold records of one type.
// The /show/table request it sends also keeps the table's type among the
// client's known types.
func NewTypeFromTable(ctx context.Context, kinetica *Kinetica, table string) (*Type, error) {
	resp, err := kinetica.ShowTable(withOwnRead(ctx), &ShowTableRequest{TableName: table, Options: map[string]string{}})
	if err != nil {
		return nil, err
	}
	return NewTypeFromTableResponse(table, resp)
}

// NewTypeFromTableResponse returns the type of a table from its /show/table
// response: the table must exist and hold records of one type. The type
// has the table's type ID.
func NewTypeFromTableResponse(table string, resp *ShowTableResponse) (*Type, error) {
	if len(resp.TypeIds) == 0 {
		return nil, NewError(KindAPI, fmt.Sprintf("Table %s does not exist.", table))
	}
	for _, typeID := range resp.TypeIds[1:] {
		if typeID != resp.TypeIds[0] {
			return nil, NewError(KindAPI, fmt.Sprintf("Table %s is not homogeneous.", table))
		}
	}
	label, err := listEntry(resp.TypeLabels, 0)
	if err != nil {
		return nil, err
	}
	schema, err := listEntry(resp.TypeSchemas, 0)
	if err != nil {
		return nil, err
	}
	properties, err := listEntry(resp.Properties, 0)
	if err != nil {
		return nil, err
	}
	t, err := NewTypeFromSchema(label, schema, properties)
	if err != nil {
		return nil, err
	}
	t.typeID = resp.TypeIds[0]
	return t, nil
}

// NewTypeFromTypeID returns the type Kinetica has of the given ID, read
// from /show/types: the type must exist ("Type <id> does not exist."). The
// type has that type ID, and the client keeps it among its known types, as
// /show/types keeps every type it describes.
func NewTypeFromTypeID(ctx context.Context, kinetica *Kinetica, typeID string) (*Type, error) {
	resp, err := kinetica.ShowTypes(withOwnRead(ctx), &ShowTypesRequest{TypeId: typeID, Label: "", Options: map[string]string{}})
	if err != nil {
		return nil, err
	}
	if len(resp.TypeIds) == 0 {
		return nil, NewError(KindAPI, fmt.Sprintf("Type %s does not exist.", typeID))
	}
	label, err := listEntry(resp.Labels, 0)
	if err != nil {
		return nil, err
	}
	schema, err := listEntry(resp.TypeSchemas, 0)
	if err != nil {
		return nil, err
	}
	properties, err := listEntry(resp.Properties, 0)
	if err != nil {
		return nil, err
	}
	t, err := NewTypeFromSchema(label, schema, properties)
	if err != nil {
		return nil, err
	}
	t.typeID = resp.TypeIds[0]
	return t, nil
}

// listEntry returns entry index of a list in a response, failing with Go's
// index wording for one that is too short.
func listEntry[E any](list []E, index int) (E, error) {
	if index < 0 || index >= len(list) {
		var zero E
		return zero, NewError(KindConfig, fmt.Sprintf("index out of range [%d] with length %d", index, len(list)))
	}
	return list[index], nil
}

// Label returns the type's label.
func (t *Type) Label() string { return t.label }

// SchemaString returns the type's Avro schema: a record named type_name,
// one field per column, named after it made Avro-safe.
func (t *Type) SchemaString() string { return t.schemaString }

// TypeID returns the ID of the type in Kinetica when the type was read from
// a table (NewTypeFromTable) or by its ID (NewTypeFromTypeID), and ""
// otherwise.
func (t *Type) TypeID() string { return t.typeID }

// ColumnCount returns the number of columns.
func (t *Type) ColumnCount() int { return len(t.columns) }

// Column returns the column at index, or nil if there is none.
func (t *Type) Column(index int) *Column {
	if index < 0 || index >= len(t.columns) {
		return nil
	}
	return t.columns[index]
}

// ColumnByName returns the column of the given name, or nil if there is
// none.
func (t *Type) ColumnByName(name string) *Column {
	if index, ok := t.columnIndices[name]; ok {
		return t.columns[index]
	}
	return nil
}

// ColumnIndex returns the index of the column of the given name, or -1 if
// there is none.
func (t *Type) ColumnIndex(name string) int {
	if index, ok := t.columnIndices[name]; ok {
		return index
	}
	return -1
}

// Columns returns the columns, in order.
func (t *Type) Columns() []*Column { return slices.Clone(t.columns) }

// ShardKeyIndices returns the indices of the shard key columns.
func (t *Type) ShardKeyIndices() []int { return slices.Clone(t.shardKeyIndices) }

// PrimaryKeyIndices returns the indices of the primary key columns.
func (t *Type) PrimaryKeyIndices() []int { return slices.Clone(t.primaryKeyIndices) }

// HasShardKey reports whether any column is a shard key.
func (t *Type) HasShardKey() bool { return len(t.shardKeyIndices) > 0 }

// NewRecord returns a record of this type with every value null.
func (t *Type) NewRecord() *GenericRecord { return NewGenericRecord(t) }

// BaseDefinition returns the type's base definition: each column's name and
// Avro type, and "nullable" for one that is, as
// [["id","int"],["name","string","nullable"]]. Names are written as they
// are.
func (t *Type) BaseDefinition() string {
	var b strings.Builder
	b.WriteByte('[')
	for i, column := range t.columns {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`["` + column.name + `","` + column.baseType.AvroType() + `"`)
		if column.nullable {
			b.WriteString(`,"nullable"`)
		}
		b.WriteByte(']')
	}
	b.WriteByte(']')
	return b.String()
}

// fullDefinitionTypeProperties are the properties FullDefinition takes for a
// column's type, besides those starting array, decimal or vector.
var fullDefinitionTypeProperties = []string{
	"boolean", "char1", "char2", "char4", "char8", "char16", "char32", "char64", "char128", "char256", "date",
	"datetime", "int8", "int16", "ipv4", "json", "time", "timestamp", "ulong", "uuid", "wkt",
}

// FullDefinition returns the type's full definition, a JSON array with one
// array per column: the column's name; its type property (such as char16,
// uuid, decimal(10,2) or vector(3)), the last if it has more than one, or
// else its Avro type; and then each of its other properties as an element
// of its own, in the column's order, as
// [["id","int","primary_key","shard_key"],["name","char16","nullable"]].
// Every element is a JSON string, so a quote, a backslash or a control
// character in a name is escaped.
func (t *Type) FullDefinition() string {
	isTypeProperty := func(p string) bool {
		return slices.Contains(fullDefinitionTypeProperties, p) ||
			strings.HasPrefix(p, "array") || strings.HasPrefix(p, "decimal") || strings.HasPrefix(p, "vector")
	}
	b := []byte{'['}
	for i, column := range t.columns {
		if i > 0 {
			b = append(b, ',')
		}
		columnType := column.baseType.AvroType()
		var others []string
		for _, property := range column.properties {
			if isTypeProperty(property) {
				columnType = property
			} else {
				others = append(others, property)
			}
		}
		b = append(b, '[')
		b = appendJSONString(b, column.name)
		b = append(b, ',')
		b = appendJSONString(b, columnType)
		for _, property := range others {
			b = append(b, ',')
			b = appendJSONString(b, property)
		}
		b = append(b, ']')
	}
	b = append(b, ']')
	return string(b)
}

// appendJSONString appends s to b as a JSON string: quoted, a quote and a
// backslash each escaped by a backslash, a control character written in its
// short form (\b, \t, \n, \f or \r) where it has one and as \u00XX, in
// upper-case hexadecimal, otherwise, and every other character, non-ASCII
// ones included, written as it is.
func appendJSONString(b []byte, s string) []byte {
	const hexDigits = "0123456789ABCDEF"
	b = append(b, '"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b = append(b, '\\', c)
		case c >= 0x20:
			b = append(b, c)
		case c == '\b':
			b = append(b, '\\', 'b')
		case c == '\t':
			b = append(b, '\\', 't')
		case c == '\n':
			b = append(b, '\\', 'n')
		case c == '\f':
			b = append(b, '\\', 'f')
		case c == '\r':
			b = append(b, '\\', 'r')
		default:
			b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xF])
		}
	}
	return append(b, '"')
}

// Create creates the type in Kinetica and returns its type ID, or the ID of
// an identical type that already exists.
//
// The type definition names each field after its column, as it is, with its
// Avro type (a union with null for a nullable column), and the properties of
// each column that has any are sent with it. The client keeps the type
// among its known types.
func (t *Type) Create(ctx context.Context, kinetica *Kinetica) (string, error) {
	properties := make(map[string][]string)
	definition := []byte(`{"type":"record","name":"` + recordName + `","fields":[`)
	for i, column := range t.columns {
		if i > 0 {
			definition = append(definition, ',')
		}
		// Written as Jackson writes a JSON object node: in the order the
		// keys were put
		definition = append(definition, `{"name":`...)
		definition = appendJacksonString(definition, column.name)
		definition = append(definition, `,"type":`...)
		definition = append(definition, avroFieldType(column)...)
		definition = append(definition, '}')
		if len(column.properties) > 0 {
			properties[column.name] = slices.Clone(column.properties)
		}
	}
	definition = append(definition, "]}"...)
	resp, err := kinetica.CreateType(ctx, &CreateTypeRequest{
		TypeDefinition: string(definition),
		Label:          t.label,
		Properties:     properties,
		Options:        map[string]string{},
	})
	if err != nil {
		return "", err
	}
	return resp.TypeId, nil
}

// String describes the type as {"label":"l","columns":[...]}, the label
// written as appendAvroString writes a string and each column by its
// String.
func (t *Type) String() string {
	b := []byte(`{"label":`)
	b = appendAvroString(b, t.label)
	b = append(b, `,"columns":[`...)
	for i, column := range t.columns {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, column.String()...)
	}
	return string(append(b, "]}"...))
}

// Equal reports whether two types have the same label and equal columns, in
// the same order; the type ID is not compared. Two nil types are equal.
func (t *Type) Equal(other *Type) bool {
	if t == nil || other == nil {
		return t == other
	}
	return t.label == other.label && slices.EqualFunc(t.columns, other.columns, (*Column).Equal)
}

// TypeBuilder builds a Type column by column:
//
//	t, err := kinetica.NewTypeBuilder("employee").
//		AddIntColumn("id").PrimaryKey().
//		AddStringColumn("name").
//		AddDoubleColumn("salary").Nullable().
//		Build()
//
// PrimaryKey, ShardKey and Nullable apply to the column added last with one
// of the Add...Column methods, not to one given to AddColumn. The first
// error is reported by Build.
type TypeBuilder struct {
	label   string
	columns []*Column
	pending *pendingColumn
	err     error
}

// pendingColumn is a column of a TypeBuilder still taking properties.
type pendingColumn struct {
	name       string
	columnType ColumnType
	properties []string
}

// NewTypeBuilder returns a builder of a type with the given label.
func NewTypeBuilder(label string) *TypeBuilder {
	return &TypeBuilder{label: label}
}

func (b *TypeBuilder) finishPending() {
	if b.pending == nil {
		return
	}
	column, err := NewColumn(b.pending.name, b.pending.columnType, b.pending.properties...)
	b.pending = nil
	if err != nil {
		if b.err == nil {
			b.err = err
		}
		return
	}
	b.columns = append(b.columns, column)
}

func (b *TypeBuilder) add(name string, columnType ColumnType, properties ...string) *TypeBuilder {
	b.finishPending()
	b.pending = &pendingColumn{name: name, columnType: columnType, properties: properties}
	return b
}

func (b *TypeBuilder) mark(property string) *TypeBuilder {
	if b.pending != nil && !slices.Contains(b.pending.properties, property) {
		b.pending.properties = append(b.pending.properties, property)
	}
	return b
}

// AddColumn adds a column made beforehand.
func (b *TypeBuilder) AddColumn(column *Column) *TypeBuilder {
	b.finishPending()
	if column == nil && b.err == nil {
		b.err = NewError(KindConfig, fmt.Sprintf("Column %d must not be nil.", len(b.columns)))
	}
	b.columns = append(b.columns, column)
	return b
}

// AddIntColumn adds an int column.
func (b *TypeBuilder) AddIntColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeInteger)
}

// AddLongColumn adds a long column.
func (b *TypeBuilder) AddLongColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeLong)
}

// AddFloatColumn adds a float column.
func (b *TypeBuilder) AddFloatColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeFloat)
}

// AddDoubleColumn adds a double column.
func (b *TypeBuilder) AddDoubleColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeDouble)
}

// AddStringColumn adds a string column.
func (b *TypeBuilder) AddStringColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeString)
}

// AddBytesColumn adds a bytes column.
func (b *TypeBuilder) AddBytesColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeBytes)
}

// AddTimestampColumn adds a timestamp column: a long with the timestamp
// property.
func (b *TypeBuilder) AddTimestampColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeTimestamp, "timestamp")
}

// AddDateColumn adds a date column: a string with the date property.
func (b *TypeBuilder) AddDateColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeDate, "date")
}

// AddBooleanColumn adds a boolean column: an int with the boolean property.
func (b *TypeBuilder) AddBooleanColumn(name string) *TypeBuilder {
	return b.add(name, ColumnTypeBoolean, "boolean")
}

// PrimaryKey makes the column added last a primary key column.
func (b *TypeBuilder) PrimaryKey() *TypeBuilder { return b.mark("primary_key") }

// ShardKey makes the column added last a shard key column.
func (b *TypeBuilder) ShardKey() *TypeBuilder { return b.mark("shard_key") }

// Nullable makes the column added last nullable.
func (b *TypeBuilder) Nullable() *TypeBuilder { return b.mark("nullable") }

// Build returns the type, or the first error met building it.
func (b *TypeBuilder) Build() (*Type, error) {
	b.finishPending()
	if b.err != nil {
		return nil, b.err
	}
	return NewType(b.label, b.columns...)
}
