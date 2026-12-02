# SQL Client API

This document describes the SQL client of the Kinetica Go API. Statements are run through Kinetica's
`/execute/sql` endpoint over the same `*kinetica.Kinetica` connection as the rest of the API, so they
share its authentication, TLS and HA failover.

For `/execute/sql` itself (its options and response fields), see
[example/EXECUTE_SQL_GUIDE.md](example/EXECUTE_SQL_GUIDE.md). For `database/sql`, use the separate
Kinetica SQL driver.

## Overview

| Component | Description |
|-----------|-------------|
| `Kinetica.Execute` / `Kinetica.Query` | A statement's count affected, a query's records |
| `SQLIterator` | A query's records as `GenericRecord`s, a batch at a time |
| `SQLParameters` | A statement's `query_parameters` |
| `SQLClient` | Runs SQL and pages through large results |
| `BatchingSQLClient` | Batches `INSERT` statements through the `BulkInserter` for high-throughput loading |
| `SQLResult` / `SQLRow` | A query's JSON-encoded results, with typed accessors |
| `SQLHints` | Kinetica's SQL hints, as an inline comment or as `/execute/sql` options |
| `SQLError` | The error of `SQLClient`, `BatchingSQLClient`, `SQLResult`, `SQLRow` and the INSERT parser |
| `ParseInsertStatement` / `ParseSQLLiteral` / `ParseSQLValue` | A parser of `INSERT INTO ... VALUES` statements, and of their values into records |

## Quick Start

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

func main() {
    ctx := context.Background()
    options := kinetica.NewKineticaOptions().SetUsername("admin").SetPassword("password")
    db, err := kinetica.Connect(ctx, []string{"http://localhost:9191"}, options)
    if err != nil {
        log.Fatal(err)
    }
    defer db.Close()

    client, err := kinetica.NewSQLClient(db)
    if err != nil {
        log.Fatal(err)
    }

    result, err := client.Execute(ctx, "SELECT id, name FROM my_table ORDER BY id LIMIT 10")
    if err != nil {
        log.Fatal(err)
    }
    rows, err := result.Rows()
    if err != nil {
        log.Fatal(err)
    }
    for _, row := range rows {
        id, _ := kinetica.SQLRowValue[int64](row, "column_1")
        name, _ := kinetica.SQLRowValue[string](row, "column_2")
        fmt.Printf("id=%d, name=%s\n", id, name)
    }
}
```

The complete program is [example/sql_client](example/sql_client/main.go).

## Statements and queries: Execute and Query

`Execute` and `Query` decode the binary-encoded response into `GenericRecord`s, typed by the response's
schema, and return the client's `*kinetica.Error` on failure.
[example/sql_query](example/sql_query/main.go) shows them.

```go
// The number of records a statement affected
count, err := db.Execute(ctx, "DELETE FROM my_table WHERE id > 100")
if err != nil {
    return err
}
fmt.Println(count, "deleted")

// With parameters and /execute/sql options (either may be nil)
count, err = db.ExecuteWithParameters(ctx, "INSERT INTO my_table (id, name) VALUES (?, ?)",
    kinetica.SQLParametersText(`[[1, "a"], [2, "b"]]`), map[string]string{"ttl": "5"})
if err != nil {
    return err
}

// A query's records
records, err := db.Query(ctx, "SELECT id, name FROM my_table ORDER BY id")
if err != nil {
    return err
}
defer records.Close(ctx)
for record, err := range records.All(ctx) {
    if err != nil {
        return err
    }
    id, _ := record.IntByName("id")
    name, _ := record.StrByName("name")
    fmt.Println(id, name)
}
```

`Execute` runs the statement for one record, in binary encoding, and sends an empty `query_parameters`
when given no parameters. `QueryWithParameters(ctx, sql, params, sqlOptions)` takes parameters and
options as `ExecuteWithParameters` does. Neither changes the caller's options map; the parameters replace
a `query_parameters` option.

### SQLParameters

| Constructor | Sent as `query_parameters` |
|-------------|----------------------------|
| `SQLParametersText(text)` | The text as it is: a JSON array, or an array of arrays for several rows |
| `SQLParametersValues(values...)` | A JSON array of the values as strings: `["a","b"]` |
| `SQLParametersJSON(values...)` | A JSON array of typed values: `[1,2.5,null,"a"]`; slices for several rows. Fails with `Error converting to JSON` on a value it cannot write |

### SQLIterator

`Query` returns an `SQLIterator`. `NewSQLIterator` makes one with options:

```go
records, err := kinetica.NewSQLIterator(ctx, db, "SELECT * FROM large_table",
    kinetica.WithSQLIteratorBatchSize(5000),                         // 10000 by default
    kinetica.WithSQLIteratorOptions(map[string]string{"ttl": "10"})) // /execute/sql options
if err != nil {
    return err
}
defer records.Close(ctx)

fmt.Println("records:", records.Size())
for records.HasNext() {
    record, err := records.Next(ctx)
    if err != nil {
        return err
    }
    fmt.Println(record)
}
```

- The first batch is fetched when the iterator is made, and each next one when the current one is done,
  from the offset the records received so far reach.
- The query runs with a paging table of the iterator's own, a UUID with `_` for `-`, which replaces any
  `paging_table` option; `SetSQLOptions` replaces the options, keeping it.
- `Next` past the end asks the server once more, then fails with a `KindConfig` error, `No more records
  exist in result set.`
- **Close the iterator**: `Close(ctx)` drops the tables the query made (the paging table and those of
  `result_table_list`), and returns the failures joined. Nothing else drops them, though the server may
  expire them.
- An `SQLIterator` is not safe for concurrent use: use it from one goroutine at a time.

## SQLClient

`NewSQLClient(db)` returns a client that asks for JSON-encoded responses and, from `Execute`, for as
many records as the server returns at once (`EndOfSet`, -9999, capped by the server's
`max_get_records_size`). The options `WithSQLClientLimit(n)` and `WithSQLClientEncoding(e)` change
those defaults; since `SQLResult` reads JSON only, an encoding other than `"json"` is refused.

An `SQLClient` holds no state of its own and is safe for concurrent use.

```go
// Run a statement
result, err := client.Execute(ctx, "SELECT COUNT(*) FROM users")

// At most 100 records from the 10th (offset 10, limit 100)
result, err = client.ExecutePaged(ctx, "SELECT * FROM users ORDER BY id", 10, 100)

// With /execute/sql options, sent as they are
result, err = client.ExecuteWithOptions(ctx, "SELECT * FROM large_table", 0, 1000,
    map[string]string{"distributed_operations": "true"})
```

A failed request returns an `*SQLError` of kind `SQLErrorKinetica`, whose `Cause` is the client's
`*kinetica.Error` (a statement the server refuses is `KindAPI`).

**Never build a statement from untrusted input.** `SQLClient` sends statements as they are: validate or
escape external values, or pass them as `query_parameters` (see
[example/EXECUTE_SQL_GUIDE.md](example/EXECUTE_SQL_GUIDE.md)).

## SQLResult

### Metadata

```go
result.TotalRecords()   // total_number_of_records: the whole query's, before offset and limit
result.CountAffected()  // count_affected: records inserted, updated or deleted
result.HasMore()        // has_more_records
result.PagingTable()    // (name, true) when the response names a paging table
result.Info()           // the response's info map
result.JSONResponse()   // the records as the server encoded them
result.Response()       // the *ExecuteSqlResponse itself
```

### Reading values

The server names a result's columns `column_1`, `column_2`, ... The accessors take those names unless
the result maps them (see [Column names](#column-names)). Each comes as a method that decodes into a
pointer, and as a generic function:

```go
count, err := kinetica.SQLResultScalar[int64](result)            // first value of the first column
names, err := kinetica.SQLResultColumn[string](result, "column_2") // a whole column
name, err := kinetica.SQLResultValue[string](result, 0, "column_2") // row 0 of column_2
n, err := result.RowCount()
columns, err := result.ColumnNames() // column_1, column_2, ... by number

var ids []int64
err = result.Column("column_1", &ids)
```

### Rows

```go
rows, err := result.Rows()
if err != nil {
    return err
}
for _, row := range rows {
    id, err := kinetica.SQLRowValue[int64](row, "column_1")
    if err != nil {
        return err
    }
    score, err := kinetica.SQLRowValueOpt[float64](row, "column_3") // nil when null
    if err != nil {
        return err
    }
    if null, _ := row.IsNull("column_2"); null {
        fmt.Println(id, "has no column_2")
    }
    fmt.Println(id, score)
}
```

`SQLRow` also has `Get(column, dest)`, `GetOpt(column, dest)`, `Raw(column)`, `HasColumn(column)` and
`Columns()`.

### Decoding into structs

```go
type User struct {
    ID   int64  `json:"column_1"`
    Name string `json:"column_2"`
}
users, err := kinetica.SQLResultDecode[User](result)
```

Each row is decoded as `encoding/json` decodes an object of its columns, so a field missing from the row,
or null in it, is left at its zero value.

### Conversions

Values stay JSON until they are read, and convert strictly: a number converts to an integer type only
when it is an integer in range, a string never converts to a number, and a null converts only into a
pointer or an interface (or a type that decodes JSON itself), so reading a null into an `int64` is an
`SQLErrorTypeConversion` error. A number read into an `any` is a `json.Number`, which keeps a 64-bit
integer's precision.

### Column names

`Headers()` returns the server's names of the columns (`column_headers`), and `DataTypes()` their types
(`column_datatypes`). `NewSQLResultWithColumnNames` maps `column_1`, `column_2`, ... to names; the
accessors then take either name:

```go
headers, err := result.Headers() // ["id", "name", "email"]
named := kinetica.NewSQLResultWithColumnNames(result.Response(), headers...)
rows, err := named.Rows()
id, err := kinetica.SQLRowValue[int64](rows[0], "id")
```

Where several columns share a name, the lowest-numbered is read.

### Determinism and concurrency

Where a choice of column is needed, `SQLResult` uses the lowest-numbered: the row count and `Scalar` come
from `column_1`, and `ColumnNames` lists the columns by number. The records are parsed once, on first
use, so an `SQLResult` is safe for concurrent use.

## Pagination

### Page by page

```go
stats, err := client.ExecutePaginated(ctx, "SELECT * FROM large_table ORDER BY id", 10000,
    func(page *kinetica.SQLResult, pageNum uint64) (bool, error) {
        rows, err := page.Rows()
        if err != nil {
            return false, err
        }
        // ... process rows ...
        return true, nil // false stops early
    })
fmt.Printf("%d pages, %d rows of %d\n", stats.PagesFetched, stats.RowsFetched, stats.TotalRecords)
```

Pages are numbered from 0, and the page on which the callback stops is counted. An error from the
callback stops the paging and is returned as it is.

### All at once

```go
result, err := client.ExecuteAll(ctx, "SELECT * FROM large_table ORDER BY id", 10000)
n, _ := result.RowCount()
```

`ExecuteAll` holds every record in memory; prefer `ExecutePaginated` for large results.

Both move on by the number of records each page actually holds, so a page the server cuts short at its
`max_get_records_size` loses no records; both stop at a page with none, and refuse a page size below 1.
When the first page has a paging table, the next pages are read from it in the query's order, by sending
the query again with its `paging_table` option set to the table.

### By hand

```go
first, err := client.ExecutePaged(ctx, query, 0, 1000)
next, err := client.ExecutePaged(ctx, query, 1000, 1000)
```

With a paging table (see below), send the query again with the same `paging_table` option to read the
next pages from the table, in the query's order. `FetchNextPage(ctx, pagingTable, offset, limit)` runs
`SELECT * FROM pagingTable`: its records come in the table's order, which need not be the query's.

## Paging tables

When asked with the `paging_table` or `paging_table_ttl` option, the server keeps a query's materialized
results (of a GROUP BY or a join, for example) in a paging table between pages, and names it in the
response's `paging_table`, along with any other tables it made in `result_table_list` of its info. **The
caller owns these tables**: they stay until they are cleared, or until their TTL (in minutes) expires.
`ExecuteAll` and `ExecutePaginated` leave them in place. To clear them, pass `ClearResultTables` the
result `ExecuteAll` returns, which names the paging table it read through, or the first page
`ExecutePaginated` hands its callback.

```go
hints := kinetica.NewSQLHints().SetPagingTable("my_schema.my_paging").SetPagingTableTTL(5)
first, err := client.ExecuteWithOptions(ctx, query, 0, 1000, hints.ToOptionsMap())
if err != nil {
    return err
}
if _, ok := first.PagingTable(); ok {
    defer client.ClearResultTables(ctx, first)
    next, err := client.ExecuteWithOptions(ctx, query, 1000, 1000, hints.ToOptionsMap())
    if err != nil {
        return err
    }
    fmt.Println(next.RowCount())
}
```

`ClearResultTables` clears the paging table of a result and the tables of its `result_table_list`, each
once: a table that no longer exists is not an error, every table is tried, and the failures are returned
joined.

## Batching INSERT statements: BatchingSQLClient

`BatchingSQLClient` takes plain SQL but batches `INSERT INTO ... VALUES` statements: their rows become
`GenericRecord`s of the table's type, buffered per table, and flushed through the shard-aware
`BulkInserter`. Every other statement is run at once.
[example/sql_batching](example/sql_batching/main.go) shows it.

```go
hints := kinetica.NewSQLHints().SetUpdateOnExistingPK(true) // upsert
client, err := kinetica.NewBatchingSQLClient(db, 10000, 8, kinetica.WithBatchingHints(hints))
if err != nil {
    return err
}
for i := 0; i < 1_000_000; i++ {
    if _, err := client.Execute(ctx, fmt.Sprintf("INSERT INTO my_table (id, name) VALUES (%d, 'user_%d')", i, i)); err != nil {
        return err
    }
}
stats, err := client.Close(ctx)
fmt.Printf("%d inserted, %d updated at %.0f rec/s\n", stats.RecordsInserted, stats.RecordsUpdated, stats.RecordsPerSecond)
```

`NewBatchingSQLClient(db, batchSize, numWorkers, options...)` takes the batch size (at least 1), the
flush workers of each `BulkInserter` (one per CPU when below 1), and the options
`WithBatchingInserterOptions(*BulkInserterOptions)` and `WithBatchingHints(*SQLHints)`.

- **INSERTs.** An `INSERT INTO table (columns) VALUES (...), ...` statement (`INSERT INTO` with one
  space, any case) is batched. An INSERT with no column list, an `INSERT INTO ... SELECT`, one that
  carries inline hints (a comment holding `KI_HINT`, such as `/* KI_HINT_UPDATE_ON_EXISTING_PK */`), and
  one with a comment before it or among its rows are run as they are, as any other statement, so that
  they behave as they would run directly. `ParseInsertStatement` reads a batched INSERT and
  `ParseSQLValue` its values (see [The INSERT parser](#the-insert-parser)).
- **Names.** A quoted identifier matches its column exactly, and an unquoted one exactly or else in any
  case; a doubled `""` in a quoted identifier is one `"`. A table name is unquoted part by part, so
  `"my_schema"."t"` and `my_schema.t` name the same table, whose type is read once.
- **Flushes.** When a table has the batch size of records buffered, they are flushed through the table's
  `BulkInserter`, which sends them in batches of the batch size; a flush waits for them to land. The
  inserter is made at the table's first flush and kept for the next, and is made again after `SetHints`
  or a failed flush. `Close` closes them all. `Flush(ctx)` and `Close(ctx)` flush every table, in the
  order first named.
- **Other statements** run through an `SQLClient`, with the hints' options, once every buffer is flushed,
  so that they see the records; `Execute` returns their result, and nil for a buffered INSERT.
- **Hints.** The hints' `update_on_existing_pk` and `ignore_existing_pk`, when set, replace those of the
  `BulkInserter` options, in every constructor and after `SetHints`, which can turn them off. The batch
  size hint is sent with other statements only: the client's batch size sets the flushes.
- **Statistics.** `Stats()` and `Close` return `BatchingStats`: the INSERTs buffered, the records
  inserted and updated, the flushes, the milliseconds since the first statement and the records per
  second. `PendingCount()` is the records buffered.
- **Failures.** An INSERT that cannot be read, names a column the table does not have, or has a value its
  column cannot take fails with a Parse or ColumnNotFound `SQLError`, buffering none of its rows and not
  counted. A flush that does not insert every record fails with a Kinetica `SQLError` whose cause is a
  `*BatchingFlushError`: the `BulkInserter`'s errors and the number of records refused, and the records it
  was not given (all of them when it could not be made). The records leave the buffer either way.

```go
_, err = client.Close(ctx)
var flushErr *kinetica.BatchingFlushError
if errors.As(err, &flushErr) {
    fmt.Printf("%d records of %s refused: %s\n", flushErr.FailedRecordCount, flushErr.Table, flushErr.Errors[0].Message)
}
```

A `BatchingSQLClient` is safe for concurrent use; its methods run one at a time. After `Close`,
`Execute` and `Flush` fail, and `Close` returns the statistics again.

## SQLHints

`SQLHints` holds Kinetica's SQL hints. Each is unset until its setter is called, and the setters chain:

```go
hints := kinetica.NewSQLHints().
    SetUpdateOnExistingPK(true). // upsert
    SetBatchSize(10000).
    SetDistributedOperations(true).
    AddCustomHint("KI_HINT_GROUP_BY_PK")

hints.ToInlineHint()
// "/* KI_HINT_UPDATE_ON_EXISTING_PK, KI_HINT_BATCH_SIZE(10000), KI_HINT_GROUP_BY_PK */"
hints.ToOptionsMap()
// {"update_on_existing_pk": "true", "batch_size": "10000", "distributed_operations": "true"}
```

- **Inline**: `ToInlineHint` writes `KI_HINT_UPDATE_ON_EXISTING_PK` and `KI_HINT_IGNORE_EXISTING_PK` when
  set to true, `KI_HINT_BATCH_SIZE(n)` when set, then the custom hints in the order added; `""` when there
  are none.
- **Options**: `ToOptionsMap` returns every hint set, false ones included, other than the custom hints:
  `update_on_existing_pk`, `ignore_existing_pk`, `batch_size`, `distributed_operations`,
  `distributed_joins`, `cost_based_optimization`, `rule_based_optimization`, `parallel_execution`,
  `plan_cache`, `results_caching`, `late_materialization`, `ssq_optimization`, `preserve_dict_encoding`,
  `ttl`, `paging_table`, `paging_table_ttl`, `prepare_mode`, `query_parameters`,
  `validate_change_column` and `use_approx_count_distinct`. `MergeInto(options)` adds them to a map,
  replacing what is there.
- `IsEmpty`, `Clone`, and the getters `BatchSize()`, `UpdateOnExistingPK()` and `IgnoreExistingPK()`,
  which also say whether the hint is set.

With `query_parameters`, the 7.2.3 server applies an upsert from the inline hint, not from the
`update_on_existing_pk` option alone: write both.

## The INSERT parser

`ParseInsertStatement` takes apart an `INSERT INTO table (columns) VALUES (...), (...)` statement,
matching its keywords in any ASCII case, and `ParseSQLLiteral` reads one of its values:

```go
parsed, err := kinetica.ParseInsertStatement("INSERT INTO t (id, name) VALUES (1, 'it''s')")
// parsed.TableName "t", parsed.Columns ["id", "name"], parsed.ValueRows [["1", "'it''s'"]]
literal := kinetica.ParseSQLLiteral(parsed.ValueRows[0][1])
// literal.Text "it's", literal.Quoted true
id, err := kinetica.ParseSQLLiteral(parsed.ValueRows[0][0]).Int32()
```

A column list is required, `INSERT INTO ... SELECT` is refused, and values are kept as written:
`NULL`, quoted strings with their quotes, and expressions such as `ST_MAKEPOINT(1, 2)` as one value.
`ParseSQLLiteral` takes the quotes off a quoted value and collapses only the doubled quote of its own
kind: `'it''s'` is `it's`, and `'he said ""hi""'` keeps both pairs. `SQLLiteral` converts a value with `Bool`, `Int32`, `Int64`, `Float32`, `Float64` and `Bytes` (an even
number of hexadecimal digits, or the text's own bytes).

`ParseSQLValue(value, column)` (or `SQLLiteral.Value(column)`) converts a value to the value of a
record's column, by the column's base type, so that a statement's rows become `GenericRecord`s of the
table's type:

```go
recordType, err := kinetica.NewTypeFromTable(ctx, db, "my_table")
parsed, err := kinetica.ParseInsertStatement("INSERT INTO my_table (id, active, note) VALUES (1, true, 'it''s')")
record := recordType.NewRecord()
for i, column := range parsed.Columns {
    value, err := kinetica.ParseSQLValue(parsed.ValueRows[0][i], recordType.ColumnByName(column))
    // ...
    if err := record.PutByName(column, value); err != nil {
        return err
    }
}
_, err = kinetica.InsertRecordsTyped(ctx, db, "my_table", []*kinetica.GenericRecord{record}, nil)
```

`NULL` is null for any column; int, long, float and double columns (boolean, int8, int16 and timestamp
included) read a decimal number of their type, and `true` or `false` as 1 or 0; string columns take the
text, `true` and `false` included, and bytes columns its bytes.

## Error Handling

`Execute`, `Query` and `SQLIterator` return the client's `*kinetica.Error`. Every error of `SQLClient`,
`BatchingSQLClient`, `SQLResult`, `SQLRow` and the INSERT parser is an `*SQLError`, whose `Error()`
gives:

| Kind | Text |
|------|------|
| `SQLErrorParse` | `Result parse error: <message>` |
| `SQLErrorTypeConversion` | `Type conversion error: <message>` |
| `SQLErrorColumnNotFound` | `Column not found: <column>` |
| `SQLErrorRowIndexOutOfBounds` | `Row index <i> out of bounds (len=<n>)` |
| `SQLErrorEmptyResult` | `Empty result set when value expected` |
| `SQLErrorKinetica` | `Kinetica error: <the client's error>`, such as `Kinetica error: API error: <server message>` |

Test for a kind with `errors.Is`, anywhere in a chain; the client's error underneath a Kinetica error is
reachable the same way:

```go
count, err := kinetica.SQLResultScalar[int64](result)
switch {
case errors.Is(err, kinetica.SQLErrorEmptyResult):
    // no rows
case errors.Is(err, kinetica.SQLErrorTypeConversion):
    // not an integer
}

_, err = client.Execute(ctx, "SELECT * FROM missing")
var sqlErr *kinetica.SQLError
if errors.As(err, &sqlErr) && errors.Is(err, kinetica.KindAPI) {
    fmt.Println(kinetica.ErrorMessage(sqlErr.Cause)) // the server's message
}
```
