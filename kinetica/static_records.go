package kinetica

// Records of a Go struct type, the struct's fields being the record's
// columns, described by struct tags.

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// structPlan is how values of a struct type are records: the columns its
// fields are.
type structPlan struct {
	// goType is the struct type; pointer reports that records are pointers
	// to it.
	goType  reflect.Type
	pointer bool
	fields  []structField

	typeOnce sync.Once
	typ      *Type
	typeErr  error
	// bindings caches a *structBinding per *Type records are decoded by.
	bindings sync.Map
	// encodings caches a *structEncoding per *Type records are written as.
	encodings sync.Map
}

// structField is a field of a struct that is a column.
type structField struct {
	goName     string
	index      []int
	column     string
	properties []string
	// nullable reports a pointer field, whose nil is null.
	nullable bool
	// kind is the kind of the field's value, after the pointer.
	kind     reflect.Kind
	baseType ColumnBaseType
}

var structPlans sync.Map // reflect.Type -> *structPlan or error

// structPlanOf returns the plan of record type rt: a struct, or a pointer to
// one.
func structPlanOf(rt reflect.Type) (*structPlan, error) {
	if cached, ok := structPlans.Load(rt); ok {
		if err, isErr := cached.(error); isErr {
			return nil, err
		}
		return cached.(*structPlan), nil
	}
	plan, err := newStructPlan(rt)
	if err != nil {
		structPlans.Store(rt, err)
		return nil, err
	}
	actual, _ := structPlans.LoadOrStore(rt, plan)
	if err, isErr := actual.(error); isErr {
		return nil, err
	}
	return actual.(*structPlan), nil
}

func newStructPlan(rt reflect.Type) (*structPlan, error) {
	plan := &structPlan{goType: rt}
	if rt.Kind() == reflect.Pointer {
		plan.pointer, plan.goType = true, rt.Elem()
	}
	if plan.goType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("records of type %s are neither *GenericRecord nor a struct", rt)
	}
fields:
	for _, f := range reflect.VisibleFields(plan.goType) {
		if !f.IsExported() || f.Anonymous && indirectKind(f.Type) == reflect.Struct {
			continue
		}
		// A field promoted through an embedded pointer may not be there
		for i := 1; i < len(f.Index); i++ {
			if plan.goType.FieldByIndex(f.Index[:i]).Type.Kind() == reflect.Pointer {
				continue fields
			}
		}
		field, skip, err := newStructField(f)
		if err != nil {
			return nil, err
		}
		if !skip {
			plan.fields = append(plan.fields, field)
		}
	}
	return plan, nil
}

func indirectKind(t reflect.Type) reflect.Kind {
	if t.Kind() == reflect.Pointer {
		return t.Elem().Kind()
	}
	return t.Kind()
}

// newStructField reads a field's column from its type and tags: its kinetica
// tag, "name,property,...", or "-" to leave it out; else the name of its
// avro tag; else its own name.
func newStructField(f reflect.StructField) (structField, bool, error) {
	field := structField{goName: f.Name, index: f.Index, column: f.Name}
	if tag, ok := f.Tag.Lookup("kinetica"); ok {
		if tag == "-" {
			return field, true, nil
		}
		parts := strings.Split(tag, ",")
		if name := strings.TrimSpace(parts[0]); name != "" {
			field.column = name
		}
		for _, property := range parts[1:] {
			if property = strings.TrimSpace(property); property != "" {
				field.properties = append(field.properties, property)
			}
		}
	} else if tag, ok := f.Tag.Lookup("avro"); ok {
		if tag == "-" {
			return field, true, nil
		}
		if name, _, _ := strings.Cut(tag, ","); name != "" {
			field.column = name
		}
	}

	t := f.Type
	if t.Kind() == reflect.Pointer {
		field.nullable, t = true, t.Elem()
	}
	field.kind = t.Kind()
	switch field.kind {
	case reflect.Bool, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint8, reflect.Uint16:
		field.baseType = BaseTypeInteger
	case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint32, reflect.Uint64:
		field.baseType = BaseTypeLong
	case reflect.Float32:
		field.baseType = BaseTypeFloat
	case reflect.Float64:
		field.baseType = BaseTypeDouble
	case reflect.String:
		field.baseType = BaseTypeString
	case reflect.Slice:
		if t.Elem().Kind() != reflect.Uint8 {
			return field, false, fmt.Errorf("field %s of type %s cannot hold a column's value", f.Name, f.Type)
		}
		field.baseType = BaseTypeBytes
	default:
		return field, false, fmt.Errorf("field %s of type %s cannot hold a column's value", f.Name, f.Type)
	}
	// An int8 or int16 field is an int8 or int16 column, unless its tag gives
	// the column a type
	if implied := smallIntegerProperties[field.kind]; implied != "" {
		if columnType, _ := resolveColumnType(BaseTypeInteger, field.properties); columnType == ColumnTypeInteger {
			field.properties = append(field.properties, implied)
		}
	}
	if field.nullable && !slices.Contains(field.properties, "nullable") {
		field.properties = append(field.properties, "nullable")
	}
	return field, false, nil
}

// smallIntegerProperties are the properties an int8 or int16 field's column
// has.
var smallIntegerProperties = map[reflect.Kind]string{reflect.Int8: "int8", reflect.Int16: "int16"}

// newType returns the type of the plan's records, with the given label.
func (p *structPlan) newType(label string) (*Type, error) {
	columns := make([]*Column, 0, len(p.fields))
	for _, field := range p.fields {
		column, err := newColumn(field.column, field.baseType, slices.Clone(field.properties))
		if err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	return NewType(label, columns...)
}

// recordType returns the type records of the plan are encoded by.
func (p *structPlan) recordType() (*Type, error) {
	p.typeOnce.Do(func() { p.typ, p.typeErr = p.newType("") })
	return p.typ, p.typeErr
}

// values returns the column values of record v, a value of the plan's
// record type.
func (p *structPlan) values(v reflect.Value) ([]Value, error) {
	if p.pointer {
		if v.IsNil() {
			return nil, NewError(KindAvro, encodeFailurePrefix+"record :: null")
		}
		v = v.Elem()
	}
	values := make([]Value, len(p.fields))
	for i := range p.fields {
		field := &p.fields[i]
		fv := v.FieldByIndex(field.index)
		if field.nullable {
			if fv.IsNil() {
				continue
			}
			fv = fv.Elem()
		}
		switch field.kind {
		case reflect.Bool:
			values[i] = BoolValue(fv.Bool())
		case reflect.Int8, reflect.Int16, reflect.Int32:
			values[i] = IntValue(int32(fv.Int()))
		case reflect.Uint8, reflect.Uint16:
			values[i] = IntValue(int32(fv.Uint()))
		case reflect.Int, reflect.Int64:
			values[i] = LongValue(fv.Int())
		case reflect.Uint, reflect.Uint32, reflect.Uint64:
			u := fv.Uint()
			if u > math.MaxInt64 {
				return nil, NewError(KindAvro, fmt.Sprintf("%srecord :: value %d of field %s is beyond the range of a long",
					encodeFailurePrefix, u, field.goName))
			}
			values[i] = LongValue(int64(u))
		case reflect.Float32:
			values[i] = FloatValue(float32Field(fv))
		case reflect.Float64:
			values[i] = DoubleValue(fv.Float())
		case reflect.String:
			values[i] = StringValue(fv.String())
		default:
			values[i] = BytesValue(fv.Bytes())
		}
	}
	return values, nil
}

// structEncoding is how records of a plan are written as records of a type:
// each of the type's columns from the field bound to it by name.
type structEncoding struct {
	plan *structPlan
	t    *Type
	// fields holds per column of t the field written into it.
	fields []*structField
}

// encoding returns how the plan's records are written as records of t: each
// column from the field fieldOf binds it to, so the fields may be in any
// order and of other numeric types than their columns. A column no field
// matches fails, a nullable one included; a field no column matches is not
// written. It is built once per type and kept.
func (p *structPlan) encoding(t *Type) (*structEncoding, error) {
	if cached, ok := p.encodings.Load(t); ok {
		return cached.(*structEncoding), nil
	}
	encoding := &structEncoding{plan: p, t: t, fields: make([]*structField, len(t.columns))}
	for c, column := range t.columns {
		f := p.fieldOf(column.name, t.fieldNames[c])
		if f < 0 {
			return nil, NewError(KindConfig, fmt.Sprintf("Column %s has no match in %s.", column.name, p.goType))
		}
		encoding.fields[c] = &p.fields[f]
	}
	actual, _ := p.encodings.LoadOrStore(t, encoding)
	return actual.(*structEncoding), nil
}

// appendRecord appends record v, a value of the plan's record type, to dst
// in Avro binary form as a record of the encoding's type: its columns in
// order, each field's value converted to its column's type (see
// structField.columnValue). A failure leaves dst as it was.
func (e *structEncoding) appendRecord(dst []byte, v reflect.Value) ([]byte, error) {
	if e.plan.pointer {
		if v.IsNil() {
			return dst, NewError(KindAvro, encodeFailurePrefix+"record :: null")
		}
		v = v.Elem()
	}
	start := len(dst)
	for c, column := range e.t.columns {
		field := e.fields[c]
		var fv reflect.Value
		if len(field.index) == 1 {
			fv = v.Field(field.index[0])
		} else {
			fv = v.FieldByIndex(field.index)
		}
		var value Value
		var err error
		if !field.nullable {
			value, err = field.columnValue(fv, column)
		} else if !fv.IsNil() {
			value, err = field.columnValue(fv.Elem(), column)
		}
		if err != nil {
			return dst[:start], err
		}
		if dst, err = appendColumnValue(dst, column, e.t.fieldNames[c], value); err != nil {
			return dst[:start], NewError(KindAvro, err.Error())
		}
	}
	return dst, nil
}

// columnValue returns the value of a field, fv, as its column takes it: a
// number converted to the column's int, long, float or double, and refused
// where it does not fit, never wrapped around or clamped. A bool is 1 or 0.
// A whole number must be within an int column's range (every one a field
// holds fits a long column but an unsigned one beyond a long's); a floating
// point number loses its fraction in an int or long column and must then be
// within its range, a NaN being refused; a finite double must be within a
// float column's range, where it is rounded to a float's precision. A value
// of another kind than its column's (a number for a string column, say) is
// returned as it is, for the writer to refuse.
func (f *structField) columnValue(fv reflect.Value, column *Column) (Value, error) {
	base := column.baseType
	var i int64
	switch f.kind {
	case reflect.String:
		return StringValue(fv.String()), nil
	case reflect.Slice:
		return BytesValue(fv.Bytes()), nil
	case reflect.Float32:
		x := float32Field(fv)
		switch base {
		case BaseTypeDouble:
			return DoubleValue(float64(x)), nil
		case BaseTypeInteger, BaseTypeLong:
			return f.wholeColumnValue(float64(x), column)
		}
		return FloatValue(x), nil
	case reflect.Float64:
		x := fv.Float()
		switch base {
		case BaseTypeFloat:
			narrowed := float32(x)
			if math.IsInf(float64(narrowed), 0) && !math.IsInf(x, 0) {
				return Value{}, f.outOfRange(x, column, "")
			}
			return FloatValue(narrowed), nil
		case BaseTypeInteger, BaseTypeLong:
			return f.wholeColumnValue(x, column)
		}
		return DoubleValue(x), nil
	case reflect.Bool:
		if fv.Bool() {
			i = 1
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := fv.Uint()
		if u > math.MaxInt64 {
			switch base {
			case BaseTypeFloat:
				return FloatValue(float32(u)), nil
			case BaseTypeDouble:
				return DoubleValue(float64(u)), nil
			case BaseTypeInteger:
				return Value{}, f.outOfRange(u, column, int32Range)
			}
			return Value{}, f.outOfRange(u, column, int64Range)
		}
		i = int64(u)
	default:
		i = fv.Int()
	}
	switch base {
	case BaseTypeInteger:
		if i < math.MinInt32 || i > math.MaxInt32 {
			return Value{}, f.outOfRange(i, column, int32Range)
		}
		return IntValue(int32(i)), nil
	case BaseTypeLong:
		return LongValue(i), nil
	case BaseTypeFloat:
		return FloatValue(float32(i)), nil
	case BaseTypeDouble:
		return DoubleValue(float64(i)), nil
	}
	if f.baseType == BaseTypeLong {
		return LongValue(i), nil
	}
	return IntValue(int32(i)), nil
}

// The ranges of an int and a long column, as an out of range value's
// message gives them.
const (
	int32Range = " (-2147483648 to 2147483647)"
	int64Range = " (-9223372036854775808 to 9223372036854775807)"
)

// wholeColumnValue returns floating point number x as the value of an int
// or long column: its fraction dropped, toward zero, and refused if it is
// then beyond the column's range, or is a NaN.
func (f *structField) wholeColumnValue(x float64, column *Column) (Value, error) {
	whole := math.Trunc(x)
	if column.baseType == BaseTypeInteger {
		if x != x || whole < math.MinInt32 || whole > math.MaxInt32 {
			return Value{}, f.outOfRange(x, column, int32Range)
		}
		return IntValue(int32(whole)), nil
	}
	// 2^63 is one more than the largest long, and -2^63 the smallest
	if x != x || whole < -0x1p63 || whole >= 0x1p63 {
		return Value{}, f.outOfRange(x, column, int64Range)
	}
	return LongValue(int64(whole)), nil
}

// outOfRange is the failure of a field's value its column's type cannot
// hold, bounds being the type's range in parentheses, if it is given.
func (f *structField) outOfRange(value any, column *Column, bounds string) error {
	return NewError(KindAvro, fmt.Sprintf("%srecord :: value %v of field %s does not fit column %s of type %s%s",
		encodeFailurePrefix, value, f.goName, column.name, column.baseType.AvroType(), bounds))
}

// structBinding binds the fields of a plan to the columns of a type records
// are decoded by: each column to a field of its name, ignoring case. A field
// with no column is left as it is.
type structBinding struct {
	plan    *structPlan
	columns []int // per field, the column index, or -1
	t       *Type
}

// bind returns the binding of the plan's fields to t's columns: each column
// is bound to the field of its exact name, else to the first field whose
// name is the same once both are lower-cased, else to the field named after
// its Avro field. A column no field matches fails; where columns match one
// field, the last is read into it.
func (p *structPlan) bind(t *Type) (*structBinding, error) {
	if cached, ok := p.bindings.Load(t); ok {
		return cached.(*structBinding), nil
	}
	binding := &structBinding{plan: p, columns: make([]int, len(p.fields)), t: t}
	for i := range binding.columns {
		binding.columns[i] = -1
	}
	for c, column := range t.columns {
		f := p.fieldOf(column.name, t.fieldNames[c])
		if f < 0 {
			return nil, NewError(KindConfig, fmt.Sprintf("Column %s has no match in %s.", column.name, p.goType))
		}
		binding.columns[f] = c
	}
	p.bindings.Store(t, binding)
	return binding, nil
}

// fieldOf returns the index of the field a column binds to, or -1.
func (p *structPlan) fieldOf(column, avroField string) int {
	for i := range p.fields {
		if p.fields[i].column == column {
			return i
		}
	}
	lower := strings.ToLower(column)
	for i := range p.fields {
		if strings.ToLower(p.fields[i].column) == lower {
			return i
		}
	}
	for i := range p.fields {
		if p.fields[i].column == avroField {
			return i
		}
	}
	return -1
}

// set sets dst, a value of the plan's record type, from a record's values.
func (b *structBinding) set(dst reflect.Value, values []Value) error {
	v := dst
	if b.plan.pointer {
		p := reflect.New(b.plan.goType)
		dst.Set(p)
		v = p.Elem()
	}
	for i := range b.plan.fields {
		c := b.columns[i]
		if c < 0 {
			continue
		}
		field := &b.plan.fields[i]
		if err := field.set(v.FieldByIndex(field.index), values[c], b.t.columns[c]); err != nil {
			return decodeFailure(err.Error())
		}
	}
	return nil
}

// set sets a field from a column's value: null as nil or the zero value,
// an integer into an integer, boolean or floating point field it fits, a
// floating point number into a floating point field, a string into a string
// field and bytes into a byte slice. A double is rounded to a float32
// field's precision, and refused if it is finite and beyond a float32's
// range; an infinity or a NaN is kept.
func (f *structField) set(fv reflect.Value, v Value, column *Column) error {
	if v.kind == ValueNull {
		fv.SetZero()
		return nil
	}
	if f.nullable {
		p := reflect.New(fv.Type().Elem())
		fv.Set(p)
		fv = p.Elem()
	}
	mismatch := func() error {
		return fmt.Errorf("value %s of column %s cannot be read into field %s of type %s",
			v, column.name, f.goName, fv.Type())
	}
	switch f.kind {
	case reflect.Bool:
		if v.kind != ValueInt && v.kind != ValueLong {
			return mismatch()
		}
		fv.SetBool(v.i != 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if (v.kind != ValueInt && v.kind != ValueLong) || fv.OverflowInt(v.i) {
			return mismatch()
		}
		fv.SetInt(v.i)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if (v.kind != ValueInt && v.kind != ValueLong) || v.i < 0 || fv.OverflowUint(uint64(v.i)) {
			return mismatch()
		}
		fv.SetUint(uint64(v.i))
	case reflect.Float32, reflect.Float64:
		switch v.kind {
		case ValueFloat:
			if f.kind == reflect.Float32 {
				setFloat32Field(fv, v.float32())
			} else {
				fv.SetFloat(v.f)
			}
		case ValueDouble:
			// A finite number beyond a float32's range would become an
			// infinity; one that only loses precision is rounded
			if f.kind == reflect.Float32 && !math.IsInf(v.f, 0) && math.IsInf(float64(float32(v.f)), 0) {
				return mismatch()
			}
			fv.SetFloat(v.f)
		case ValueInt, ValueLong:
			fv.SetFloat(float64(v.i))
		default:
			return mismatch()
		}
	case reflect.String:
		if v.kind != ValueString {
			return mismatch()
		}
		fv.SetString(v.s)
	default:
		if v.kind != ValueBytes {
			return mismatch()
		}
		fv.SetBytes(v.b)
	}
	return nil
}

// float32Type is the type float32.
var float32Type = reflect.TypeOf(float32(0))

// float32Field returns the value of a float32 field, every bit of it:
// reflect.Value.Float widens it to a float64, which sets a signaling NaN's
// quiet bit.
func float32Field(fv reflect.Value) float32 {
	if fv.CanAddr() {
		return *reflect.NewAt(float32Type, fv.Addr().UnsafePointer()).Interface().(*float32)
	}
	return float32(fv.Float())
}

// setFloat32Field sets a float32 field to f, every bit of it, which
// reflect.Value.SetFloat would lose for a signaling NaN.
func setFloat32Field(fv reflect.Value, f float32) {
	*reflect.NewAt(float32Type, fv.Addr().UnsafePointer()).Interface().(*float32) = f
}

// NewTypeFromStruct returns the type of records of struct type T, with the
// given label. Each exported field of T, embedded structs' included, is a
// column, in order:
//
//   - named and given properties by the field's kinetica tag,
//     "name,property,...", or left out by "-"; failing that, named by the
//     field's avro tag, or else by the field itself;
//   - of type int for a bool, int8, int16, int32, uint8 or uint16 field,
//     long for an int, int64, uint, uint32 or uint64 field, float for a
//     float32, double for a float64, string for a string and bytes for a
//     []byte;
//   - nullable for a pointer to one of these, nil being null.
//
// An int8 or int16 field's column has the int8 or int16 property, unless
// the field's tag gives the column a type; no other property is implied by
// a field's Go type: a bool field is an int column unless its tag gives it
// the boolean property. For example:
//
//	type Employee struct {
//		ID     int32    `kinetica:"id,primary_key"`
//		Name   string   `kinetica:"name,char64"`
//		Salary *float64 `kinetica:"salary"`
//		Hired  int64    `kinetica:"hired,timestamp"`
//	}
//
// Records of such a struct are encoded by this type, each field converted
// exactly, where the type they are sent as is not known (EncodeRecords, the
// typed endpoints), so the fields must then be the table's columns, in
// order. Where it is known (EncodeRecordsWithType, a BulkInserter), each
// column is written from the field of its name, whatever the fields' order,
// its number converted to the column's type and refused if it does not fit.
//
// Records are decoded by the type the server gives: each column into the
// field of its name
// (in any case, an exact match first, or else the field named after the
// column's Avro field), converted where the value fits the field: an
// integer beyond the field's range, or a finite double beyond a float32
// field's, fails the decoding, and a double that only loses precision is
// rounded. A column no field matches fails the decoding and the encoding
// alike ("Column x has no match in T."); a field no column matches is left
// as it is, and not written.
func NewTypeFromStruct[T any](label string) (*Type, error) {
	plan, err := structPlanOf(reflect.TypeOf((*T)(nil)).Elem())
	if err != nil {
		return nil, NewError(KindConfig, err.Error())
	}
	return plan.newType(label)
}
