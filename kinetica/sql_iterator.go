package kinetica

// Running SQL statements and iterating over a query's records, with the
// parameters they take.

import (
	"context"
	"fmt"
	"iter"
	"strings"

	"github.com/google/uuid"
)

// SQLParameters are the parameters of a statement, sent as its
// query_parameters option: a text sent as it is (SQLParametersText), or
// values sent as a JSON array, of strings (SQLParametersValues) or of typed
// values (SQLParametersJSON).
type SQLParameters struct {
	text   string
	values []string
	isList bool
}

// SQLParametersText returns parameters sent as text, as it is: a JSON array
// (or an array of arrays, for several rows), such as `[1, "a"]`.
func SQLParametersText(text string) *SQLParameters {
	return &SQLParameters{text: text}
}

// SQLParametersValues returns parameters sent as a JSON array of the values,
// as strings, written as Jackson writes them: ["a","b"].
func SQLParametersValues(values ...string) *SQLParameters {
	return &SQLParameters{values: append([]string{}, values...), isList: true}
}

// SQLParametersJSON returns parameters sent as a JSON array of the values,
// written by appendJacksonValue: nil as null; a bool; an integer or a
// *big.Int as its digits; a float64 as formatDouble writes it, quoted when
// it is NaN or infinite (100.0, 1.0E20, "NaN"); a string escaped as
// appendJacksonString escapes one; a []byte as its base64 text; and a slice
// as an array, so that the parameters of several rows are slices of their
// values. SQLParametersJSON(1, 2.5, nil, "a") is sent as [1,2.5,null,"a"]. A
// value that cannot be written, a channel say, fails with a KindAPI error,
// "Error converting to JSON: " followed by the values.
func SQLParametersJSON(values ...any) (*SQLParameters, error) {
	text, err := appendJacksonValue(nil, append([]any{}, values...))
	if err != nil {
		return nil, newErrorWithCause(KindAPI, fmt.Sprintf("Error converting to JSON: %v", values), err)
	}
	return &SQLParameters{text: string(text)}, nil
}

// QueryParameters returns the query_parameters option the parameters are
// sent as.
func (p *SQLParameters) QueryParameters() string {
	if !p.isList {
		return p.text
	}
	b := []byte{'['}
	for i, value := range p.values {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJacksonString(b, value)
	}
	return string(append(b, ']'))
}

// sqlOptionsWith returns a copy of sqlOptions (none when nil), with the
// query_parameters option of params when params is not nil.
func sqlOptionsWith(params *SQLParameters, sqlOptions map[string]string) map[string]string {
	options := make(map[string]string, len(sqlOptions)+1)
	for key, value := range sqlOptions {
		options[key] = value
	}
	if params != nil {
		options["query_parameters"] = params.QueryParameters()
	}
	return options
}

// Execute runs a SQL statement, such as DML or DDL, and returns the number of
// records it affected, sending an empty query_parameters. Use Query to read
// a query's records.
func (kinetica *Kinetica) Execute(ctx context.Context, sql string) (int64, error) {
	return kinetica.ExecuteWithParameters(ctx, sql, SQLParametersText(""), nil)
}

// ExecuteWithParameters runs a SQL statement with params (none when nil) and
// sqlOptions (none when nil, and not changed), and returns the number of
// records it affected. params replaces a query_parameters option. The
// statement is run for one record, in binary encoding, and its response
// decoded.
func (kinetica *Kinetica) ExecuteWithParameters(ctx context.Context, sql string, params *SQLParameters, sqlOptions map[string]string) (int64, error) {
	response, err := kinetica.ExecuteSqlTypedWithRequest(ctx, &ExecuteSqlRequest{
		Statement:        sql,
		Offset:           0,
		Limit:            1,
		Encoding:         "binary",
		RequestSchemaStr: "",
		Data:             [][]byte{},
		Options:          sqlOptionsWith(params, sqlOptions),
	})
	if err != nil {
		return 0, err
	}
	return response.CountAffected, nil
}

// Query runs a SQL query and returns an iterator over its records, fetched
// DefaultSQLIteratorBatchSize at a time. Close the iterator when done.
func (kinetica *Kinetica) Query(ctx context.Context, sql string) (*SQLIterator, error) {
	return kinetica.QueryWithParameters(ctx, sql, nil, nil)
}

// QueryWithParameters runs a SQL query with params (none when nil) and
// sqlOptions (none when nil, and not changed), and returns an iterator over
// its records. params replaces a query_parameters option. Close the iterator
// when done.
func (kinetica *Kinetica) QueryWithParameters(ctx context.Context, sql string, params *SQLParameters, sqlOptions map[string]string) (*SQLIterator, error) {
	return NewSQLIterator(ctx, kinetica, sql, WithSQLIteratorOptions(sqlOptionsWith(params, sqlOptions)))
}

// DefaultSQLIteratorBatchSize is the number of records an SQLIterator
// fetches at a time unless told otherwise.
const DefaultSQLIteratorBatchSize int32 = 10000

// sqlIteratorConfig holds what the SQLIteratorOptions set.
type sqlIteratorConfig struct {
	batchSize  int32
	sqlOptions map[string]string
}

// SQLIteratorOption sets how an SQLIterator runs its query.
type SQLIteratorOption func(*sqlIteratorConfig)

// WithSQLIteratorBatchSize sets the number of records fetched at a time,
// DefaultSQLIteratorBatchSize by default.
func WithSQLIteratorBatchSize(batchSize int32) SQLIteratorOption {
	return func(c *sqlIteratorConfig) {
		c.batchSize = batchSize
	}
}

// WithSQLIteratorOptions sets the /execute/sql options the query is run
// with. The map is copied, and a paging_table option in it is replaced: the
// iterator pages through a table of its own.
func WithSQLIteratorOptions(sqlOptions map[string]string) SQLIteratorOption {
	return func(c *sqlIteratorConfig) {
		c.sqlOptions = sqlOptions
	}
}

// SQLIterator iterates over the records a SQL query returns, a batch at a
// time.
//
// The query is run with a paging table of the iterator's own, so that its
// batches are read from the same results; the first batch is fetched when
// the iterator is made. Close drops the tables the query made, the paging
// table among them; nothing else drops them, though the server may expire
// them.
//
// Iterate with HasNext and Next, or with All:
//
//	records, err := db.Query(ctx, "SELECT id, name FROM t")
//	if err != nil { ... }
//	defer records.Close(ctx)
//	for record, err := range records.All(ctx) {
//		if err != nil { ... }
//		name, _ := record.StrByName("name")
//	}
//
// An SQLIterator is not safe for concurrent use: use it from one goroutine
// at a time.
type SQLIterator struct {
	db         *Kinetica
	sql        string
	batchSize  int32
	sqlOptions map[string]string

	position int
	// records is the current batch; a record's slot is cleared when it is
	// returned.
	records         []*GenericRecord
	offset          int64
	totalCount      int64
	hasMoreRecords  bool
	pagingTableName string

	// tables holds the tables the query has made, to be dropped on close,
	// each once, in the order reported.
	tables []string
}

// NewSQLIterator runs sql on db and returns an iterator over its records,
// having fetched the first batch. The options set the batch size and the
// /execute/sql options.
func NewSQLIterator(ctx context.Context, db *Kinetica, sql string, options ...SQLIteratorOption) (*SQLIterator, error) {
	config := sqlIteratorConfig{batchSize: DefaultSQLIteratorBatchSize}
	for _, option := range options {
		option(&config)
	}
	pagingTableName := strings.ReplaceAll(uuid.NewString(), "-", "_")
	sqlOptions := make(map[string]string, len(config.sqlOptions)+1)
	for key, value := range config.sqlOptions {
		sqlOptions[key] = value
	}
	sqlOptions["paging_table"] = pagingTableName

	it := &SQLIterator{
		db:              db,
		sql:             sql,
		batchSize:       config.batchSize,
		sqlOptions:      sqlOptions,
		pagingTableName: pagingTableName,
	}
	if err := it.checkAndFetchRecords(ctx); err != nil {
		return nil, err
	}
	return it, nil
}

// SetSQLOptions replaces the /execute/sql options of the batches still to
// be fetched, keeping the iterator's paging table: a paging_table option in
// sqlOptions is replaced, as when the iterator is made. The map is copied.
func (it *SQLIterator) SetSQLOptions(sqlOptions map[string]string) {
	options := make(map[string]string, len(sqlOptions)+1)
	for key, value := range sqlOptions {
		options[key] = value
	}
	options["paging_table"] = it.pagingTableName
	it.sqlOptions = options
}

// Size returns the number of records the query returns in all, as the
// latest batch gives it.
func (it *SQLIterator) Size() int64 {
	return it.totalCount
}

// HasNext reports whether another record is to come.
func (it *SQLIterator) HasNext() bool {
	return (len(it.records) > 0 && it.position < len(it.records)) || it.hasMoreRecords
}

// Next returns the next record, fetching the next batch when this one is
// done. It fails when there are no more, with a KindConfig error: "No more
// records exist in result set."
func (it *SQLIterator) Next(ctx context.Context) (*GenericRecord, error) {
	if err := it.checkAndFetchRecords(ctx); err != nil {
		return nil, err
	}
	if it.position >= len(it.records) {
		return nil, NewError(KindConfig, "No more records exist in result set.")
	}
	record := it.records[it.position]
	it.records[it.position] = nil
	it.position++
	return record, nil
}

// All returns the records still to come, for a range loop. A failure to
// fetch a batch is yielded with a nil record, and ends the loop.
func (it *SQLIterator) All(ctx context.Context) iter.Seq2[*GenericRecord, error] {
	return func(yield func(*GenericRecord, error) bool) {
		for it.HasNext() {
			record, err := it.Next(ctx)
			if !yield(record, err) || err != nil {
				return
			}
		}
	}
}

// Close drops the tables the query made: the paging table and the tables of
// result_table_list, each with no_error_if_not_exists. Every table is tried;
// a table that cannot be dropped is logged at debug level, and the failures
// are returned joined.
func (it *SQLIterator) Close(ctx context.Context) error {
	return clearSQLTables(ctx, it.db, it.tables)
}

// checkAndFetchRecords fetches the next batch when the current one is done
// and the query may have more.
func (it *SQLIterator) checkAndFetchRecords(ctx context.Context) error {
	if len(it.records) > 0 && it.position < len(it.records) {
		return nil
	}
	it.records = nil
	it.position = 0
	if it.offset > it.totalCount {
		return nil
	}
	if err := it.executeSQL(ctx); err != nil {
		return err
	}
	// Move on by the records received, which the server's
	// max_get_records_size may cap.
	it.offset += int64(len(it.records))
	return nil
}

// executeSQL fetches the batch at the iterator's offset.
func (it *SQLIterator) executeSQL(ctx context.Context) error {
	response, err := it.db.ExecuteSqlTypedWithRequest(ctx, &ExecuteSqlRequest{
		Statement:        it.sql,
		Offset:           it.offset,
		Limit:            int64(it.batchSize),
		Encoding:         "binary",
		RequestSchemaStr: "",
		Data:             [][]byte{},
		Options:          it.sqlOptions,
	})
	if err != nil {
		return err
	}
	it.records = response.Data
	it.totalCount = response.TotalNumberOfRecords
	it.hasMoreRecords = response.HasMoreRecords && len(it.records) > 0

	logTrace(it.db.Logger(), "Retrieved <%d/%d> records using offset/batch <%d/%d> for query <%s>",
		len(it.records), it.totalCount, it.offset, it.batchSize, it.sql)

	if it.totalCount == 0 {
		return nil
	}
	it.pagingTableName = response.PagingTable
	it.tables = appendSQLResultTables(it.tables, response.PagingTable, response.Info)
	return nil
}
