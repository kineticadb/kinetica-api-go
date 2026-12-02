package kinetica

// SQLError, the error of the SQL helpers.

import "fmt"

// SQLErrorKind classifies an *SQLError.
//
// SQLErrorKind implements error, so a caller can test for a kind anywhere in
// an error chain with errors.Is:
//
//	if errors.Is(err, kinetica.SQLErrorColumnNotFound) { ... }
type SQLErrorKind int

const (
	// SQLErrorParse: a response, an INSERT statement or one of its values
	// could not be parsed.
	SQLErrorParse SQLErrorKind = iota + 1
	// SQLErrorTypeConversion: a value could not be converted to the type
	// asked for.
	SQLErrorTypeConversion
	// SQLErrorColumnNotFound: a result or row has no column of the name asked
	// for.
	SQLErrorColumnNotFound
	// SQLErrorRowIndexOutOfBounds: a result has no row of the index asked
	// for.
	SQLErrorRowIndexOutOfBounds
	// SQLErrorEmptyResult: a value was asked of a result that has none.
	SQLErrorEmptyResult
	// SQLErrorKinetica: a request failed, or was refused before it was sent;
	// the SQLError's Cause is the client's error.
	SQLErrorKinetica
)

var sqlErrorKindNames = map[SQLErrorKind]string{
	SQLErrorParse:               "Parse",
	SQLErrorTypeConversion:      "TypeConversion",
	SQLErrorColumnNotFound:      "ColumnNotFound",
	SQLErrorRowIndexOutOfBounds: "RowIndexOutOfBounds",
	SQLErrorEmptyResult:         "EmptyResult",
	SQLErrorKinetica:            "Kinetica",
}

// String returns the kind's name, such as "Parse" or "Kinetica".
func (k SQLErrorKind) String() string {
	if name, ok := sqlErrorKindNames[k]; ok {
		return name
	}
	return "Unknown"
}

// Error makes an SQLErrorKind usable as an errors.Is target.
func (k SQLErrorKind) Error() string {
	return "kinetica SQL " + k.String() + " error"
}

// SQLError is the error of SQLClient, BatchingSQLClient, SQLResult, SQLRow
// and the INSERT parser. Error gives texts such as "Column not found: name"
// or "Kinetica error: API error: <server message>".
type SQLError struct {
	// Kind classifies the error.
	Kind SQLErrorKind
	// Msg is the message of a Parse or TypeConversion error, or the name of
	// the column a ColumnNotFound error did not find.
	Msg string
	// Index is the row asked for, and Len the number of rows, of a
	// RowIndexOutOfBounds error.
	Index, Len int
	// Cause is the error underneath: the client's error (usually an *Error)
	// of a Kinetica error, or the JSON or strconv error a Parse or
	// TypeConversion error came from. It may be nil.
	Cause error
}

// Error returns the error's text.
func (e *SQLError) Error() string {
	switch e.Kind {
	case SQLErrorParse:
		return "Result parse error: " + e.Msg
	case SQLErrorTypeConversion:
		return "Type conversion error: " + e.Msg
	case SQLErrorColumnNotFound:
		return "Column not found: " + e.Msg
	case SQLErrorRowIndexOutOfBounds:
		return fmt.Sprintf("Row index %d out of bounds (len=%d)", e.Index, e.Len)
	case SQLErrorEmptyResult:
		return "Empty result set when value expected"
	case SQLErrorKinetica:
		if e.Cause == nil {
			return "Kinetica error: " + e.Msg
		}
		return "Kinetica error: " + e.Cause.Error()
	}
	return e.Msg
}

// Unwrap returns the cause, if any, so that errors.Is and errors.As reach
// the client's *Error of a Kinetica error.
func (e *SQLError) Unwrap() error {
	return e.Cause
}

// Is reports whether target is this error's kind, so errors.Is(err,
// SQLErrorEmptyResult) holds for an EmptyResult error anywhere in a chain.
func (e *SQLError) Is(target error) bool {
	if k, ok := target.(SQLErrorKind); ok {
		return e.Kind == k
	}
	return false
}

// newSQLParseError returns a Parse error.
func newSQLParseError(msg string, cause error) *SQLError {
	return &SQLError{Kind: SQLErrorParse, Msg: msg, Cause: cause}
}

// newSQLTypeConversionError returns a TypeConversion error.
func newSQLTypeConversionError(msg string, cause error) *SQLError {
	return &SQLError{Kind: SQLErrorTypeConversion, Msg: msg, Cause: cause}
}

// newSQLColumnNotFoundError returns a ColumnNotFound error for column.
func newSQLColumnNotFoundError(column string) *SQLError {
	return &SQLError{Kind: SQLErrorColumnNotFound, Msg: column}
}

// newSQLKineticaError wraps the client's error err in a Kinetica error.
func newSQLKineticaError(err error) *SQLError {
	return &SQLError{Kind: SQLErrorKinetica, Cause: err}
}
