package kinetica

// The parser of INSERT INTO ... VALUES statements and of their values,
// which BatchingSQLClient uses to turn SQL INSERTs into records for a
// BulkInserter. It depends on nothing else in the package but SQLError.

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// ParsedInsert is an INSERT INTO ... VALUES statement taken apart.
type ParsedInsert struct {
	// TableName is the table as the statement names it: quotes, case and
	// schema kept.
	TableName string
	// Columns are the names of the column list, trimmed but otherwise as
	// written.
	Columns []string
	// ValueRows holds each row's values as written, trimmed: a quoted
	// string keeps its quotes, and an expression such as ST_MAKEPOINT(1, 2)
	// is one value. ParseSQLLiteral reads a value.
	ValueRows [][]string
}

// ParseInsertStatement takes apart an INSERT INTO statement of the form
//
//	INSERT INTO table (col1, col2, ...) VALUES (v1, v2, ...), (v1, v2, ...), ...
//
// and fails with these Parse errors:
//
//   - The statement, trimmed, must start with INSERT INTO, in any case and
//     with one space ("Expected INSERT INTO statement"); a statement with a
//     comment before it is not an INSERT.
//   - The table name runs to the first '(' or white space after INTO ("Could
//     not find table name").
//   - The column list is between the statement's first '(' and the first ')'
//     after it ("Could not find column list", "Could not find end of column
//     list"); a column list is required.
//   - VALUES is the first occurrence of the word after the column list, in
//     any case ("Could not find VALUES keyword"), so INSERT INTO ... SELECT
//     fails here.
//   - Each row must have as many values as there are columns ("Expected 2
//     values but got 1"), and there must be a row ("No values specified").
//     Strings are quoted with ' or ", a doubled quote of the string's own
//     kind standing for one;
//     parentheses nest; text between rows is ignored, and so is a row left
//     open.
//
// Keywords are matched ignoring ASCII case only, in the statement as it is
// written rather than a case-mapped copy of it, so that non-ASCII text cannot
// shift the positions found.
func ParseInsertStatement(sql string) (*ParsedInsert, error) {
	const insertInto = "INSERT INTO"
	statement := strings.TrimSpace(sql)
	if !hasPrefixFoldASCII(statement, insertInto) {
		return nil, newSQLParseError("Expected INSERT INTO statement", nil)
	}

	afterInto := strings.TrimLeftFunc(statement[len(insertInto):], unicode.IsSpace)
	tableEnd := strings.IndexFunc(afterInto, func(r rune) bool { return r == '(' || unicode.IsSpace(r) })
	if tableEnd < 0 {
		return nil, newSQLParseError("Could not find table name", nil)
	}
	tableName := strings.TrimSpace(afterInto[:tableEnd])

	columnsStart := strings.IndexByte(statement, '(')
	if columnsStart < 0 {
		return nil, newSQLParseError("Could not find column list", nil)
	}
	columnsEnd := strings.IndexByte(statement[columnsStart:], ')')
	if columnsEnd < 0 {
		return nil, newSQLParseError("Could not find end of column list", nil)
	}
	columnsEnd += columnsStart
	columns := strings.Split(statement[columnsStart+1:columnsEnd], ",")
	for i, column := range columns {
		columns[i] = strings.TrimSpace(column)
	}

	const values = "VALUES"
	valuesPos := indexFoldASCII(statement[columnsEnd+1:], values)
	if valuesPos < 0 {
		return nil, newSQLParseError("Could not find VALUES keyword", nil)
	}
	rows, err := parseInsertValueRows(statement[columnsEnd+1+valuesPos+len(values):], len(columns))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, newSQLParseError("No values specified", nil)
	}
	return &ParsedInsert{TableName: tableName, Columns: columns, ValueRows: rows}, nil
}

// parseInsertValueRows reads the rows after VALUES, each of which must have
// expectedColumns values. The characters it acts on are ASCII, so it reads
// bytes: the bytes of other characters are copied as they are.
func parseInsertValueRows(text string, expectedColumns int) ([][]string, error) {
	var (
		rows       [][]string
		row        []string
		value      strings.Builder
		inString   bool
		stringChar byte
		depth      int
	)
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case (c == '\'' || c == '"') && !inString:
			inString = true
			stringChar = c
			value.WriteByte(c)
		case inString && c == stringChar:
			value.WriteByte(c)
			inString = false
		case c == '(' && !inString:
			depth++
			if depth > 1 {
				value.WriteByte(c)
			}
		case c == ')' && !inString:
			depth--
			if depth == 0 {
				// The end of a row
				if v := strings.TrimSpace(value.String()); v != "" {
					row = append(row, v)
				}
				value.Reset()
				if len(row) != expectedColumns {
					return nil, newSQLParseError(fmt.Sprintf("Expected %d values but got %d", expectedColumns, len(row)), nil)
				}
				rows = append(rows, row)
				row = nil
			} else if depth > 0 {
				value.WriteByte(c)
			}
		case c == ',' && !inString && depth == 1:
			// A value separator
			row = append(row, strings.TrimSpace(value.String()))
			value.Reset()
		case c == ',' && !inString && depth == 0:
			// A row separator
		case depth > 0 || inString:
			value.WriteByte(c)
		}
	}
	return rows, nil
}

// hasPrefixFoldASCII reports whether s starts with prefix, ignoring ASCII
// case.
func hasPrefixFoldASCII(s, prefix string) bool {
	return len(s) >= len(prefix) && equalFoldASCII(s[:len(prefix)], prefix)
}

// indexFoldASCII returns the index of the first occurrence of sub in s,
// ignoring ASCII case, or -1.
func indexFoldASCII(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if equalFoldASCII(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

// equalFoldASCII reports whether a and b are equal, ignoring ASCII case.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

// lowerASCII returns c lower-cased if it is an ASCII capital.
func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// SQLLiteral is one value of an INSERT statement's VALUES, read without
// regard to the type of the column it is for:
//
//   - the value is trimmed;
//   - NULL, in any case and unquoted, is null;
//   - a value that starts and ends with ' (or with ") is a quoted string:
//     its quotes are removed, then each doubled quote of the kind that
//     encloses it becomes one (two single quotes in a single-quoted string,
//     two double quotes in a double-quoted one), and a doubled quote of the
//     other kind is kept as it is;
//   - anything else, a number, true or false, or an expression, is kept as
//     it is.
//
// Its methods convert it to the value of a column: Bool, Int32, Int64,
// Float32, Float64, Bytes, or Text for a string column; Value (in
// sql_value.go) picks the one a record's column takes.
type SQLLiteral struct {
	// Text is the value: trimmed, and for a quoted string, without its
	// quotes and with its doubled enclosing quotes made single.
	Text string
	// Quoted reports whether the value was a quoted string.
	Quoted bool
	// Null reports whether the value was an unquoted NULL.
	Null bool
}

// ParseSQLLiteral reads value, one of a ParsedInsert's values, as SQLLiteral
// describes. A lone quote is kept as it is.
func ParseSQLLiteral(value string) SQLLiteral {
	trimmed := strings.TrimSpace(value)
	if equalFoldASCII(trimmed, "null") {
		return SQLLiteral{Text: trimmed, Null: true}
	}
	if n := len(trimmed); n >= 2 && (trimmed[0] == '\'' || trimmed[0] == '"') && trimmed[n-1] == trimmed[0] {
		quote := trimmed[:1]
		return SQLLiteral{Text: strings.ReplaceAll(trimmed[1:n-1], quote+quote, quote), Quoted: true}
	}
	return SQLLiteral{Text: trimmed}
}

// Bool reports whether the text is true or false, in any case, quoted or
// not, and which.
func (l SQLLiteral) Bool() (value, ok bool) {
	switch {
	case equalFoldASCII(l.Text, "true"):
		return true, true
	case equalFoldASCII(l.Text, "false"):
		return false, true
	}
	return false, false
}

// Int32 reads the text as a decimal int32, with an optional sign, or fails
// with a Parse error.
func (l SQLLiteral) Int32() (int32, error) {
	value, err := strconv.ParseInt(l.Text, 10, 32)
	if err != nil {
		return 0, newSQLParseError(err.Error(), err)
	}
	return int32(value), nil
}

// Int64 reads the text as a decimal int64, with an optional sign, or fails
// with a Parse error.
func (l SQLLiteral) Int64() (int64, error) {
	value, err := strconv.ParseInt(l.Text, 10, 64)
	if err != nil {
		return 0, newSQLParseError(err.Error(), err)
	}
	return value, nil
}

// Float32 reads the text as a decimal float32, or fails with a Parse error.
// It takes inf, infinity and nan in any case and with a sign, and a value
// out of range as an infinity or zero; and refuses hexadecimal and '_' among
// the digits.
func (l SQLLiteral) Float32() (float32, error) {
	value, err := parseSQLFloat(l.Text, 32)
	return float32(value), err
}

// Float64 reads the text as a decimal float64, as Float32 reads a float32,
// or fails with a Parse error.
func (l SQLLiteral) Float64() (float64, error) {
	return parseSQLFloat(l.Text, 64)
}

// parseSQLFloat reads text as a float of bitSize bits, with strconv, as
// Float32 describes.
func parseSQLFloat(text string, bitSize int) (float64, error) {
	unsigned := text
	if strings.HasPrefix(text, "+") || strings.HasPrefix(text, "-") {
		unsigned = text[1:]
	}
	// strconv refuses a sign before NaN, which is taken here.
	if equalFoldASCII(unsigned, "nan") {
		return math.NaN(), nil
	}
	if strings.ContainsAny(text, "_xX") {
		err := &strconv.NumError{Func: "ParseFloat", Num: text, Err: strconv.ErrSyntax}
		return 0, newSQLParseError(err.Error(), err)
	}
	value, err := strconv.ParseFloat(text, bitSize)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, newSQLParseError(err.Error(), err)
	}
	return value, nil
}

// Bytes returns the bytes the text stands for: the bytes an even number of
// hexadecimal digits spells (none for an empty text), and the text's own
// bytes otherwise.
func (l SQLLiteral) Bytes() []byte {
	if decoded, err := hex.DecodeString(l.Text); err == nil {
		return decoded
	}
	return []byte(l.Text)
}
