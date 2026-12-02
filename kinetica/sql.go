package kinetica

// The SQL client over /execute/sql: SQLClient and PaginationStats. SQLError
// is in sql_error.go, SQLResult and SQLRow in sql_result.go, SQLHints in
// sql_hints.go, and the INSERT statement parser in sql_insert_parser.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// SQLClient runs SQL statements through /execute/sql, over the connection's
// HA failover, and returns their results as SQLResults, with helpers to page
// through large results.
//
// Statements are sent as they are given. Never build one from untrusted
// input: validate or escape external values, or pass them as
// query_parameters.
//
// # Paging tables
//
// A query whose results do not all fit in one response may leave a paging
// table on the server, when asked to by the paging_table or paging_table_ttl
// option (for a materialized result, such as a GROUP BY's) or when the server
// is configured to, named by the response's paging_table, along with the
// tables its info lists in result_table_list. The caller owns them: they stay
// until they are cleared, or until their TTL (the paging_table_ttl option)
// expires. ExecuteAll and ExecutePaginated read through the paging table of
// the first page and leave it in place. Clear them with ClearResultTables
// when done with a result.
//
// An SQLClient holds no state of its own, so it is safe for concurrent use.
type SQLClient struct {
	db       *Kinetica
	encoding string
	limit    int64
}

// SQLClientOption sets a default of an SQLClient made by NewSQLClient.
type SQLClientOption func(*SQLClient)

// WithSQLClientEncoding sets the encoding the SQLClient asks responses in,
// "json" by default. SQLResult reads JSON-encoded responses only, so
// NewSQLClient refuses any other encoding.
func WithSQLClientEncoding(encoding string) SQLClientOption {
	return func(c *SQLClient) {
		c.encoding = encoding
	}
}

// WithSQLClientLimit sets the limit of Execute, EndOfSet (-9999) by default:
// as many records as the server returns at once, which its
// max_get_records_size caps.
func WithSQLClientLimit(limit int64) SQLClientOption {
	return func(c *SQLClient) {
		c.limit = limit
	}
}

// NewSQLClient returns an SQLClient that runs statements on db, asking for
// JSON-encoded responses and, from Execute, as many records as the server
// returns at once. The options set other defaults.
//
// Since SQLResult reads JSON-encoded responses only, it refuses an encoding
// other than "json" with a Kinetica error whose cause is a KindConfig *Error.
func NewSQLClient(db *Kinetica, options ...SQLClientOption) (*SQLClient, error) {
	client := &SQLClient{db: db, encoding: "json", limit: EndOfSet}
	for _, option := range options {
		option(client)
	}
	if client.encoding != "json" {
		return nil, newSQLKineticaError(NewError(KindConfig,
			fmt.Sprintf("SQLClient reads JSON-encoded responses only; encoding %q is not supported.", client.encoding)))
	}
	return client, nil
}

// Kinetica returns the connection the client runs statements on.
func (c *SQLClient) Kinetica() *Kinetica {
	return c.db
}

// Execute runs sql from its first record, with the client's limit and no
// options.
func (c *SQLClient) Execute(ctx context.Context, sql string) (*SQLResult, error) {
	return c.ExecuteWithOptions(ctx, sql, 0, c.limit, nil)
}

// ExecutePaged runs sql for at most limit records from offset, with no
// options.
func (c *SQLClient) ExecutePaged(ctx context.Context, sql string, offset, limit int64) (*SQLResult, error) {
	return c.ExecuteWithOptions(ctx, sql, offset, limit, nil)
}

// ExecuteWithOptions runs sql for at most limit records from offset, sending
// options (nil for none) as they are: no option is added to them, and the
// map is not changed. A failed request is a Kinetica error whose cause is the
// client's error.
func (c *SQLClient) ExecuteWithOptions(ctx context.Context, sql string, offset, limit int64, options map[string]string) (*SQLResult, error) {
	if options == nil {
		options = map[string]string{}
	}
	response, err := c.db.ExecuteSql(ctx, &ExecuteSqlRequest{
		Statement:        sql,
		Offset:           offset,
		Limit:            limit,
		Encoding:         c.encoding,
		RequestSchemaStr: "",
		Data:             [][]byte{},
		Options:          options,
	})
	if err != nil {
		return nil, newSQLKineticaError(err)
	}
	return NewSQLResult(response), nil
}

// FetchNextPage reads at most limit records from offset of pagingTable, the
// paging table of an earlier result, by running SELECT * FROM pagingTable.
// The name is used as it is given.
//
// The records come in the order the paging table holds them, which need not
// be the query's: the offsets of pages read this way do not line up with
// those of the query's first page. To read a query's pages in its order,
// send the query again with ExecuteWithOptions and its paging_table option
// set to the paging table, as ExecuteAll does: the server then reads the
// records from the paging table, without running the query again.
func (c *SQLClient) FetchNextPage(ctx context.Context, pagingTable string, offset, limit int64) (*SQLResult, error) {
	return c.ExecuteWithOptions(ctx, "SELECT * FROM "+pagingTable, offset, limit, nil)
}

// ExecuteAll runs sql and reads all of its records, pageSize at a time, into
// one result. When the first page has a paging table, the pages after it are
// read from that table, in the query's order, by sending sql again with its
// paging_table option set to the table; otherwise sql is run again from the
// next offset. The result holds every page's columns, and the first page's
// count_affected, column headers and data types, schema, paging table and
// info; its total_number_of_records is the first page's, and
// has_more_records is false. The paging table read from is left in place;
// ClearResultTables, given the result, clears it (see SQLClient).
//
// It holds every record in memory: use ExecutePaginated for large results.
// It moves on by the number of records each page actually holds, so that a
// page the server cuts short at its max_get_records_size loses no records;
// it stops at a page with none, and refuses a pageSize below 1. It reads the
// paging table by sending sql again rather than with SELECT * FROM, which
// returns the records in the table's order rather than the query's, so that
// pages would repeat some records and miss others.
func (c *SQLClient) ExecuteAll(ctx context.Context, sql string, pageSize int64) (*SQLResult, error) {
	if err := checkSQLPageSize(pageSize); err != nil {
		return nil, err
	}
	first, err := c.ExecuteWithOptions(ctx, sql, 0, pageSize, nil)
	if err != nil {
		return nil, err
	}
	total := first.TotalRecords()
	firstData, err := first.parsed()
	if err != nil {
		return nil, err
	}
	received := firstData.rowCount()
	if received == 0 || int64(received) >= total {
		return first, nil
	}

	combined := make(map[string][]json.RawMessage, len(firstData.names)+2)
	for _, name := range firstData.names {
		combined[name] = append([]json.RawMessage(nil), firstData.columns[name]...)
	}
	if firstData.headers != nil {
		combined["column_headers"] = firstData.headers
	}
	if firstData.datatypes != nil {
		combined["column_datatypes"] = firstData.datatypes
	}

	pagingTable, hasPagingTable := first.PagingTable()
	for offset := int64(received); offset < total; {
		page, err := c.nextPage(ctx, sql, pagingTable, hasPagingTable, offset, pageSize)
		if err != nil {
			return nil, err
		}
		data, err := page.parsed()
		if err != nil {
			return nil, err
		}
		count := data.rowCount()
		if count == 0 {
			break
		}
		for _, name := range data.names {
			combined[name] = append(combined[name], data.columns[name]...)
		}
		offset += int64(count)
	}

	text, err := json.Marshal(combined)
	if err != nil {
		return nil, newSQLParseError(err.Error(), err)
	}
	response := first.Response()
	return NewSQLResult(&ExecuteSqlResponse{
		CountAffected:         response.CountAffected,
		ResponseSchemaStr:     response.ResponseSchemaStr,
		BinaryEncodedResponse: []byte{},
		JsonEncodedResponse:   string(text),
		TotalNumberOfRecords:  total,
		HasMoreRecords:        false,
		// Kept, so that ClearResultTables can clear the paging table the
		// pages were read through
		PagingTable: response.PagingTable,
		Info:        response.Info,
	}), nil
}

// PaginationStats sums up a query ExecutePaginated read.
type PaginationStats struct {
	// TotalRecords is the number of records of the whole result, as the
	// first page gives it.
	TotalRecords int64
	// PagesFetched is the number of pages read, the one on which the
	// callback stopped included.
	PagesFetched uint64
	// RowsFetched is the number of records of the pages read.
	RowsFetched int64
}

// ExecutePaginated runs sql and hands its records to callback a page of at
// most pageSize at a time, with the page's number, from 0. The pages after
// the first are read as ExecuteAll reads them. It stops after the last page,
// or when callback returns false, and returns the pages and records read; an
// error from callback stops it and is returned as it is. The paging table
// read from is left in place (see SQLClient).
//
// It moves on by the number of records each page actually holds, stops at a
// page with none, refuses a pageSize below 1 and reads a paging table in the
// query's order (see ExecuteAll). A page that cannot be parsed is an error.
func (c *SQLClient) ExecutePaginated(ctx context.Context, sql string, pageSize int64,
	callback func(page *SQLResult, pageNum uint64) (bool, error)) (PaginationStats, error) {
	if err := checkSQLPageSize(pageSize); err != nil {
		return PaginationStats{}, err
	}
	first, err := c.ExecuteWithOptions(ctx, sql, 0, pageSize, nil)
	if err != nil {
		return PaginationStats{}, err
	}
	total := first.TotalRecords()
	pagingTable, hasPagingTable := first.PagingTable()
	received, err := first.RowCount()
	if err != nil {
		return PaginationStats{}, err
	}
	rowsFetched := int64(received)

	pageNum := uint64(0)
	more, err := callback(first, pageNum)
	if err != nil {
		return PaginationStats{}, err
	}
	if !more || received == 0 {
		return PaginationStats{TotalRecords: total, PagesFetched: 1, RowsFetched: rowsFetched}, nil
	}

	for offset := int64(received); offset < total; {
		pageNum++
		page, err := c.nextPage(ctx, sql, pagingTable, hasPagingTable, offset, pageSize)
		if err != nil {
			return PaginationStats{}, err
		}
		count, err := page.RowCount()
		if err != nil {
			return PaginationStats{}, err
		}
		rowsFetched += int64(count)
		more, err := callback(page, pageNum)
		if err != nil {
			return PaginationStats{}, err
		}
		if !more || count == 0 {
			break
		}
		offset += int64(count)
	}
	return PaginationStats{TotalRecords: total, PagesFetched: pageNum + 1, RowsFetched: rowsFetched}, nil
}

// nextPage reads the page of sql at offset: from the paging table if the
// first page has one, by sending sql with the table as its paging_table,
// which the server reads in the query's order without running it again;
// and by running sql again otherwise.
func (c *SQLClient) nextPage(ctx context.Context, sql, pagingTable string, hasPagingTable bool, offset, pageSize int64) (*SQLResult, error) {
	if hasPagingTable {
		return c.ExecuteWithOptions(ctx, sql, offset, pageSize, map[string]string{"paging_table": pagingTable})
	}
	return c.ExecuteWithOptions(ctx, sql, offset, pageSize, nil)
}

// checkSQLPageSize refuses a page size below 1 with a Kinetica error whose
// cause is a KindConfig *Error.
func checkSQLPageSize(pageSize int64) error {
	if pageSize > 0 {
		return nil
	}
	return newSQLKineticaError(NewError(KindConfig, fmt.Sprintf("The page size must be positive, got %d.", pageSize)))
}

// ClearResultTables clears the tables the server made for result's query:
// its paging table, and when it has one, the tables its info lists in
// result_table_list, each once. A table that no longer exists is not an
// error. Every table is tried; the failures are logged at debug level, as
// SQLIterator.Close logs them, and returned joined, in a Kinetica error. A
// result without a paging table names no tables.
func (c *SQLClient) ClearResultTables(ctx context.Context, result *SQLResult) error {
	response := result.Response()
	tables := appendSQLResultTables(nil, response.PagingTable, response.Info)
	if err := clearSQLTables(ctx, c.db, tables); err != nil {
		return newSQLKineticaError(err)
	}
	return nil
}

// appendSQLResultTables appends to tables, once each, the tables the server
// says it made for a query: the paging table, then each entry of
// info["result_table_list"], split on commas with the empty entries at its
// end dropped (splitDroppingTrailingEmpty). A response without a paging
// table names none.
func appendSQLResultTables(tables []string, pagingTable string, info map[string]string) []string {
	if pagingTable == "" {
		return tables
	}
	created := []string{pagingTable}
	if list := info["result_table_list"]; list != "" {
		created = append(created, splitDroppingTrailingEmpty(list, ",")...)
	}
	for _, name := range created {
		known := false
		for _, table := range tables {
			if table == name {
				known = true
				break
			}
		}
		if !known {
			tables = append(tables, name)
		}
	}
	return tables
}

// clearSQLTables clears each of tables with no_error_if_not_exists, logging
// each failure at debug level with a message that gives the error's message
// without its kind (ErrorMessage). It returns the failures joined, or nil.
func clearSQLTables(ctx context.Context, db *Kinetica, tables []string) error {
	var failures []error
	for _, table := range tables {
		_, err := db.ClearTable(ctx, &ClearTableRequest{
			TableName:     table,
			Authorization: "",
			Options:       (&ClearTableOptions{NoErrorIfNotExists: true}).ToMap(),
		})
		if err != nil {
			msg := fmt.Sprintf("Error in deleting paging table <%s>: %s", table, ErrorMessage(err))
			db.Logger().Debug(msg)
			failures = append(failures, NewCausedError(msg, err))
		}
	}
	return errors.Join(failures...)
}
