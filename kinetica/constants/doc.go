// Package constants holds the string constants of the fields of the Kinetica
// endpoint requests and responses: the valid choices of a field, the keys of
// a map field such as a request's options, and the valid choices of each
// key. They are generated from the endpoint schemas.
//
// # Naming
//
// A constant's name joins the parts that place it:
//
//   - the request or response type: GetRecordsRequest;
//   - the field: Encoding, Options;
//   - the value, in PascalCase: the value is split into words at every
//     character that cannot be part of a Go identifier (such as '_', '.' or
//     ':'), a word written in capitals is lower-cased, and each word is
//     capitalized. The empty string is EmptyString.
//
// So the binary choice of the encoding field of GetRecordsRequest is
// GetRecordsRequestEncodingBinary, its sort_order option is
// GetRecordsRequestOptionsSortOrder, and that option's value ascending is
// GetRecordsRequestOptionsAscending. The keys of a map and the choices of each
// key share the field's namespace.
//
// The column properties a type's columns may have are also named
// Column<Value>, such as ColumnPrimaryKey; each equals the
// CreateTypeRequestProperties constant of the same value.
//
// Only the constants of the client API are generated: the internal options
// of the server, and the choices below them, are left out.
package constants
