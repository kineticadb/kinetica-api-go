package kinetica

// SQLResult and SQLRow, which read the JSON-encoded records of an
// /execute/sql response.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// SQLRow is one record of an SQLResult, its values by column name. The
// values are kept as the JSON the server sent, and converted when they are
// read: a number converts to an integer type only when it is an integer in
// range, a string never converts to a number, and a null converts only to a
// pointer or an interface (or a type that decodes JSON itself). A number
// read into an interface is a json.Number, which keeps its precision.
type SQLRow struct {
	values  map[string]json.RawMessage
	columns []string
}

// NewSQLRow returns a row of the given values, by column name. Its columns
// are ordered as SQLResult orders them: column_1, column_2, ... by number,
// then any other names alphabetically.
func NewSQLRow(values map[string]json.RawMessage) SQLRow {
	row := SQLRow{values: make(map[string]json.RawMessage, len(values)), columns: make([]string, 0, len(values))}
	for name, value := range values {
		row.values[name] = value
		row.columns = append(row.columns, name)
	}
	sortSQLColumnNames(row.columns)
	return row
}

// Get converts the value of column into dest, which must be a non-nil
// pointer. It fails with a ColumnNotFound error when the row has no such
// column, and a TypeConversion error when the value does not convert.
func (r SQLRow) Get(column string, dest any) error {
	value, ok := r.values[column]
	if !ok {
		return newSQLColumnNotFoundError(column)
	}
	if err := decodeSQLValue(value, dest); err != nil {
		return newSQLTypeConversionError(fmt.Sprintf("Failed to convert column '%s': %v", column, err), err)
	}
	return nil
}

// GetOpt converts the value of column into dest, as Get does, unless it is
// null: then it leaves dest as it is and returns false.
func (r SQLRow) GetOpt(column string, dest any) (bool, error) {
	value, ok := r.values[column]
	if !ok {
		return false, newSQLColumnNotFoundError(column)
	}
	if isJSONNull(value) {
		return false, nil
	}
	if err := r.Get(column, dest); err != nil {
		return false, err
	}
	return true, nil
}

// Raw returns the JSON value of column, or a ColumnNotFound error.
func (r SQLRow) Raw(column string) (json.RawMessage, error) {
	value, ok := r.values[column]
	if !ok {
		return nil, newSQLColumnNotFoundError(column)
	}
	return value, nil
}

// HasColumn reports whether the row has column.
func (r SQLRow) HasColumn(column string) bool {
	_, ok := r.values[column]
	return ok
}

// Columns returns the names of the row's columns, in the result's column
// order.
func (r SQLRow) Columns() []string {
	return append([]string(nil), r.columns...)
}

// IsNull reports whether the value of column is null, or returns a
// ColumnNotFound error.
func (r SQLRow) IsNull(column string) (bool, error) {
	value, ok := r.values[column]
	if !ok {
		return false, newSQLColumnNotFoundError(column)
	}
	return isJSONNull(value), nil
}

// SQLRowValue returns the value of column converted to T, as SQLRow.Get
// converts it.
func SQLRowValue[T any](row SQLRow, column string) (T, error) {
	var value T
	err := row.Get(column, &value)
	return value, err
}

// SQLRowValueOpt returns the value of column converted to T, as SQLRow.Get
// converts it, or nil when it is null.
func SQLRowValueOpt[T any](row SQLRow, column string) (*T, error) {
	var value T
	ok, err := row.GetOpt(column, &value)
	if err != nil || !ok {
		return nil, err
	}
	return &value, nil
}

// SQLResult reads the records of an /execute/sql response encoded in JSON,
// as SQLClient asks for them.
//
// The server sends a result's columns as column_1, column_2, ...; those are
// the names the accessors take, unless the result was made by
// NewSQLResultWithColumnNames. Headers returns the names the server gives the
// columns. The records are parsed on first use, once, and the accessors only
// read them, so an SQLResult is safe for concurrent use.
//
// Where a column is to be picked, SQLResult takes the lowest-numbered: the
// row count and Scalar come from column_1, and ColumnNames lists the
// columns by number.
type SQLResult struct {
	response    *ExecuteSqlResponse
	mapping     map[string]string
	mappedNames []string

	once sync.Once
	data *sqlResultData
	err  error
}

// sqlResultData is the parsed JSON of a response.
type sqlResultData struct {
	// names holds the data columns, column_1, column_2, ..., by number.
	names []string
	// columns holds the values of each data column.
	columns map[string][]json.RawMessage
	// headers and datatypes are the column_headers and column_datatypes
	// arrays, or nil.
	headers   []json.RawMessage
	datatypes []json.RawMessage
}

// rowCount returns the number of values of the first column, or 0.
func (d *sqlResultData) rowCount() int {
	if len(d.names) == 0 {
		return 0
	}
	return len(d.columns[d.names[0]])
}

// NewSQLResult returns the result of response. A nil response reads as one
// without records.
func NewSQLResult(response *ExecuteSqlResponse) *SQLResult {
	if response == nil {
		response = &ExecuteSqlResponse{}
	}
	return &SQLResult{response: response}
}

// NewSQLResultWithColumnNames returns the result of response, naming its
// columns column_1, column_2, ... with names in order. The accessors then
// take either name. Pass the names Headers returns to read the columns by
// the server's names.
func NewSQLResultWithColumnNames(response *ExecuteSqlResponse, names ...string) *SQLResult {
	result := NewSQLResult(response)
	result.mapping = make(map[string]string, len(names))
	result.mappedNames = append([]string(nil), names...)
	for i, name := range names {
		result.mapping["column_"+strconv.Itoa(i+1)] = name
	}
	return result
}

// Response returns the response the result reads.
func (r *SQLResult) Response() *ExecuteSqlResponse {
	return r.response
}

// TotalRecords returns the number of records of the query as a whole, before
// the request's offset and limit: total_number_of_records.
func (r *SQLResult) TotalRecords() int64 {
	return r.response.TotalNumberOfRecords
}

// CountAffected returns the number of records the statement inserted,
// updated or deleted: count_affected.
func (r *SQLResult) CountAffected() int64 {
	return r.response.CountAffected
}

// HasMore reports whether the query has records after these:
// has_more_records.
func (r *SQLResult) HasMore() bool {
	return r.response.HasMoreRecords
}

// PagingTable returns the name of the response's paging table, and false
// when it has none.
func (r *SQLResult) PagingTable() (string, bool) {
	return r.response.PagingTable, r.response.PagingTable != ""
}

// Info returns the response's info map.
func (r *SQLResult) Info() map[string]string {
	return r.response.Info
}

// JSONResponse returns the response's records as the server encoded them:
// json_encoded_response.
func (r *SQLResult) JSONResponse() string {
	return r.response.JsonEncodedResponse
}

// parsed parses the response's JSON once, and returns it or the Parse error
// it gave.
func (r *SQLResult) parsed() (*sqlResultData, error) {
	r.once.Do(func() {
		r.data, r.err = parseSQLResultJSON(r.response)
	})
	return r.data, r.err
}

// parseSQLResultJSON parses the JSON records of response: an empty text has
// no records, unless the response is binary-encoded, which is a Parse error;
// otherwise it must be an object of arrays, of which those named column_...,
// other than column_headers and column_datatypes, are the data columns.
func parseSQLResultJSON(response *ExecuteSqlResponse) (*sqlResultData, error) {
	data := &sqlResultData{columns: map[string][]json.RawMessage{}}
	text := response.JsonEncodedResponse
	if text == "" {
		if len(response.BinaryEncodedResponse) > 0 {
			return nil, newSQLParseError("The response is binary-encoded; SQLResult reads JSON-encoded responses only.", nil)
		}
		return data, nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		return nil, newSQLParseError(err.Error(), err)
	}
	if fields == nil {
		return nil, newSQLParseError("the response is null, not an object", nil)
	}
	for key, raw := range fields {
		var values []json.RawMessage
		if !isJSONArray(raw) {
			return nil, newSQLParseError(fmt.Sprintf("the value of %q is not an array", key), nil)
		}
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, newSQLParseError(err.Error(), err)
		}
		switch {
		case key == "column_headers":
			data.headers = values
		case key == "column_datatypes":
			data.datatypes = values
		case strings.HasPrefix(key, "column_"):
			data.names = append(data.names, key)
			data.columns[key] = values
		}
	}
	sortSQLColumnNames(data.names)
	return data, nil
}

// mappedName returns the name the result gives the data column raw.
func (r *SQLResult) mappedName(raw string) string {
	if name, ok := r.mapping[raw]; ok {
		return name
	}
	return raw
}

// resolveColumn returns the data column a name stands for: the
// lowest-numbered column mapped to it, or the name itself.
func (r *SQLResult) resolveColumn(name string) string {
	for i, mapped := range r.mappedNames {
		if mapped == name {
			return "column_" + strconv.Itoa(i+1)
		}
	}
	return name
}

// RowCount returns the number of records the response holds.
func (r *SQLResult) RowCount() (int, error) {
	data, err := r.parsed()
	if err != nil {
		return 0, err
	}
	return data.rowCount(), nil
}

// ColumnNames returns the names of the result's columns, column_1,
// column_2, ... by number unless the result maps them to other names.
func (r *SQLResult) ColumnNames() ([]string, error) {
	data, err := r.parsed()
	if err != nil {
		return nil, err
	}
	names := make([]string, len(data.names))
	for i, raw := range data.names {
		names[i] = r.mappedName(raw)
	}
	return names, nil
}

// Headers returns the names the server gives the result's columns, in order:
// the response's column_headers. It returns nil when the response has none.
func (r *SQLResult) Headers() ([]string, error) {
	data, err := r.parsed()
	if err != nil {
		return nil, err
	}
	return decodeSQLStrings("column_headers", data.headers)
}

// DataTypes returns the types the server gives the result's columns, in
// order, such as "int" or "char16": the response's column_datatypes. It
// returns nil when the response has none.
func (r *SQLResult) DataTypes() ([]string, error) {
	data, err := r.parsed()
	if err != nil {
		return nil, err
	}
	return decodeSQLStrings("column_datatypes", data.datatypes)
}

// decodeSQLStrings decodes an array of strings of the response.
func decodeSQLStrings(field string, values []json.RawMessage) ([]string, error) {
	if values == nil {
		return nil, nil
	}
	texts := make([]string, len(values))
	for i, value := range values {
		if err := json.Unmarshal(value, &texts[i]); err != nil {
			return nil, newSQLParseError(fmt.Sprintf("%s: %v", field, err), err)
		}
	}
	return texts, nil
}

// columnValues returns the values of the column a name stands for.
func (r *SQLResult) columnValues(name string) ([]json.RawMessage, error) {
	data, err := r.parsed()
	if err != nil {
		return nil, err
	}
	values, ok := data.columns[r.resolveColumn(name)]
	if !ok {
		return nil, newSQLColumnNotFoundError(name)
	}
	return values, nil
}

// Column converts every value of the column name into dest, which must
// point to a slice. It fails with a ColumnNotFound error when the result has
// no such column, and a TypeConversion error when a value does not convert.
func (r *SQLResult) Column(name string, dest any) error {
	values, err := r.columnValues(name)
	if err != nil {
		return err
	}
	target := reflect.ValueOf(dest)
	if target.Kind() != reflect.Pointer || target.IsNil() || target.Elem().Kind() != reflect.Slice {
		return newSQLTypeConversionError(fmt.Sprintf("Failed to convert column '%s': the destination must point to a slice, not %T", name, dest), nil)
	}
	slice := reflect.MakeSlice(target.Elem().Type(), len(values), len(values))
	for i, value := range values {
		if err := decodeSQLValue(value, slice.Index(i).Addr().Interface()); err != nil {
			return newSQLTypeConversionError(fmt.Sprintf("Failed to convert column '%s': %v", name, err), err)
		}
	}
	target.Elem().Set(slice)
	return nil
}

// Scalar converts the first value of the first column into dest, for a
// query such as SELECT COUNT(*). It fails with an EmptyResult error when the
// result has no value, and a TypeConversion error when it does not convert.
func (r *SQLResult) Scalar(dest any) error {
	data, err := r.parsed()
	if err != nil {
		return err
	}
	if len(data.names) == 0 || len(data.columns[data.names[0]]) == 0 {
		return &SQLError{Kind: SQLErrorEmptyResult}
	}
	if err := decodeSQLValue(data.columns[data.names[0]][0], dest); err != nil {
		return newSQLTypeConversionError(err.Error(), err)
	}
	return nil
}

// Get converts the value of column in the row of index row (from 0) into
// dest. It fails with a ColumnNotFound error when the result has no such
// column, a RowIndexOutOfBounds error when the column has no such row, and a
// TypeConversion error when the value does not convert.
func (r *SQLResult) Get(row int, column string, dest any) error {
	values, err := r.columnValues(column)
	if err != nil {
		return err
	}
	if row < 0 || row >= len(values) {
		return &SQLError{Kind: SQLErrorRowIndexOutOfBounds, Index: row, Len: len(values)}
	}
	if err := decodeSQLValue(values[row], dest); err != nil {
		return newSQLTypeConversionError(fmt.Sprintf("Failed to convert row %d column '%s': %v", row, column, err), err)
	}
	return nil
}

// Rows returns the result's records, as many as the first column has values.
// Each row holds every column that has a value at its index, under the name
// the result gives it.
func (r *SQLResult) Rows() ([]SQLRow, error) {
	data, err := r.parsed()
	if err != nil {
		return nil, err
	}
	count := data.rowCount()
	rows := make([]SQLRow, count)
	for i := range rows {
		row := SQLRow{values: make(map[string]json.RawMessage, len(data.names)), columns: make([]string, 0, len(data.names))}
		for _, raw := range data.names {
			values := data.columns[raw]
			if i >= len(values) {
				continue
			}
			name := r.mappedName(raw)
			if _, seen := row.values[name]; !seen {
				row.columns = append(row.columns, name)
			}
			row.values[name] = values[i]
		}
		rows[i] = row
	}
	return rows, nil
}

// Decode converts every record into an element of the slice dest points to,
// as encoding/json decodes an object whose fields are the row's columns: a
// struct's fields are matched by their json tags, such as `json:"column_1"`.
// It fails with a TypeConversion error when a record does not convert.
//
// As encoding/json does, it leaves a field that is missing from the row, or
// null in it, at its zero value.
func (r *SQLResult) Decode(dest any) error {
	rows, err := r.Rows()
	if err != nil {
		return err
	}
	target := reflect.ValueOf(dest)
	if target.Kind() != reflect.Pointer || target.IsNil() || target.Elem().Kind() != reflect.Slice {
		return newSQLTypeConversionError(fmt.Sprintf("the destination must point to a slice, not %T", dest), nil)
	}
	slice := reflect.MakeSlice(target.Elem().Type(), len(rows), len(rows))
	for i, row := range rows {
		if err := decodeSQLValue(row.object(), slice.Index(i).Addr().Interface()); err != nil {
			return newSQLTypeConversionError(err.Error(), err)
		}
	}
	target.Elem().Set(slice)
	return nil
}

// object returns the row as a JSON object.
func (r SQLRow) object() json.RawMessage {
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	for i, name := range r.columns {
		if i > 0 {
			buffer.WriteByte(',')
		}
		key, _ := json.Marshal(name)
		buffer.Write(key)
		buffer.WriteByte(':')
		buffer.Write(r.values[name])
	}
	buffer.WriteByte('}')
	return buffer.Bytes()
}

// SQLResultColumn returns every value of the column name converted to T, as
// SQLResult.Column converts them.
func SQLResultColumn[T any](result *SQLResult, name string) ([]T, error) {
	var values []T
	err := result.Column(name, &values)
	return values, err
}

// SQLResultScalar returns the first value of the first column converted to
// T, as SQLResult.Scalar converts it.
func SQLResultScalar[T any](result *SQLResult) (T, error) {
	var value T
	err := result.Scalar(&value)
	return value, err
}

// SQLResultValue returns the value of column in row converted to T, as
// SQLResult.Get converts it.
func SQLResultValue[T any](result *SQLResult, row int, column string) (T, error) {
	var value T
	err := result.Get(row, column, &value)
	return value, err
}

// SQLResultDecode returns every record converted to T, as SQLResult.Decode
// converts them.
func SQLResultDecode[T any](result *SQLResult) ([]T, error) {
	var values []T
	err := result.Decode(&values)
	return values, err
}

// jsonUnmarshalerType is the type of json.Unmarshaler.
var jsonUnmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// decodeSQLValue converts a JSON value into dest as encoding/json does,
// numbers read into an interface as json.Number, except that a null converts
// only into a pointer, an interface or a type that decodes JSON itself.
func decodeSQLValue(value json.RawMessage, dest any) error {
	if isJSONNull(value) {
		if destType := reflect.TypeOf(dest); destType != nil && destType.Kind() == reflect.Pointer {
			elem := destType.Elem()
			if elem.Kind() != reflect.Pointer && elem.Kind() != reflect.Interface && !destType.Implements(jsonUnmarshalerType) {
				return fmt.Errorf("invalid type: null, expected %s", elem)
			}
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	return decoder.Decode(dest)
}

// isJSONNull reports whether value is the JSON null.
func isJSONNull(value json.RawMessage) bool {
	return string(bytes.TrimSpace(value)) == "null"
}

// isJSONArray reports whether value is a JSON array.
func isJSONArray(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) > 0 && trimmed[0] == '['
}

// sortSQLColumnNames orders column names as SQLResult does: column_N by N,
// then the other names alphabetically.
func sortSQLColumnNames(names []string) {
	sort.SliceStable(names, func(i, j int) bool {
		ni, iok := sqlColumnNumber(names[i])
		nj, jok := sqlColumnNumber(names[j])
		switch {
		case iok && jok && ni != nj:
			return ni < nj
		case iok != jok:
			return iok
		}
		return names[i] < names[j]
	})
}

// sqlColumnNumber returns N of a column_N name.
func sqlColumnNumber(name string) (uint64, bool) {
	digits, ok := strings.CutPrefix(name, "column_")
	if !ok || digits == "" {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseUint(digits, 10, 64)
	return number, err == nil
}
