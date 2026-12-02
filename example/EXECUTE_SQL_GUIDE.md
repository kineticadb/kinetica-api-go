# Execute SQL Guide

The `/execute/sql` endpoint runs SQL statements: queries, DML and DDL. This guide shows the raw endpoint,
`(*kinetica.Kinetica).ExecuteSql`, as the [execute_sql](execute_sql/main.go) example uses it. For parsed
results and paging helpers, see the SQL client in [SQL_API.md](../SQL_API.md) and the
[sql_client](sql_client/main.go) example.

## Quick Start

```bash
go build -o bin/execute_sql ./example/execute_sql
./bin/execute_sql
```

## The request

```go
response, err := db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
    Statement: "SELECT * FROM employees ORDER BY id",
    Offset:    0,
    Limit:     kinetica.EndOfSet, // -9999: as many records as the server returns at once
    Encoding:  "json",            // or "binary"
    Options:   map[string]string{},
})
```

| Field | Meaning |
|-------|---------|
| `Statement` | The SQL statement |
| `Offset` | The number of initial results to skip |
| `Limit` | The maximum number of results, or `EndOfSet` (-9999); never more than the server's `max_get_records_size` |
| `Encoding` | `json` (records in `JsonEncodedResponse`) or `binary` (records in `BinaryEncodedResponse`); `NewExecuteSqlRequest()` makes a request with `binary` |
| `RequestSchemaStr`, `Data` | Binary-encoded parameter records, and their Avro schema; `query_parameters` is the JSON alternative |
| `Options` | The options below; only those given are sent |

`ExecuteSql` fails over through the HA ring. `ExecuteSqlFromURL(ctx, url, req)` sends to one head node
or worker rank, once. A statement the server refuses is an `*kinetica.Error` of kind `KindAPI`, whose
`Message()` is the server's message.

`ExecuteSqlTyped` and `ExecuteSqlTypedWithRequest` send the request in binary encoding and return the
records decoded, as `GenericRecord`s of the type the response gives them. `Kinetica.Execute` and
`Kinetica.Query` are built on them: see [SQL_API.md](../SQL_API.md) and the
[sql_query](sql_query/main.go) example.

## Inserting data

### Single row, with parameters

```go
response, err := db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
    Statement: "INSERT INTO employees (id, name, dept) VALUES (?, ?, ?)",
    Limit:     kinetica.EndOfSet,
    Encoding:  "json",
    Options:   map[string]string{"query_parameters": `[[1, "John Doe", "Engineering"]]`},
})
fmt.Println("Rows inserted:", response.CountAffected)
```

### Several rows

`query_parameters` is a JSON array of rows:

```go
Options: map[string]string{"query_parameters": `[
    [1, "John Doe", "Engineering"],
    [2, "Jane Smith", "Sales"],
    [3, "Mike Johnson", "Marketing"]
]`},
```

### Upsert: update on a primary key collision

```go
Statement: "INSERT INTO employees /* KI_HINT_UPDATE_ON_EXISTING_PK */ (id, name, dept) VALUES (?, ?, ?)",
Options: map[string]string{
    "query_parameters":      `[[1, "John Doe", "Management"]]`,
    "update_on_existing_pk": "true",
},
```

With `query_parameters`, the 7.2.3 server takes the upsert from the inline hint: with the option alone it
refuses the collision ("Primary Key already exists and update_on_existing_pk not specified").
`kinetica.SQLHints` writes the hint (`ToInlineHint`) and the options (`ToOptionsMap`).

## Querying data

```go
response, err := db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
    Statement: "SELECT dept, COUNT(*) AS n, AVG(salary) AS average FROM employees GROUP BY dept",
    Limit:     kinetica.EndOfSet,
    Encoding:  "json",
    Options:   map[string]string{},
})
fmt.Println("Total records:", response.TotalNumberOfRecords)
fmt.Println(response.JsonEncodedResponse)
```

The JSON response holds the records by column: `column_1`, `column_2`, ... are arrays of the columns'
values, `column_headers` their names and `column_datatypes` their types:

```json
{"column_1":["Engineering","Sales"],"column_2":[3,2],"column_3":[99000.0,86500.0],
 "column_headers":["dept","n","average"],"column_datatypes":["char16","long","double"]}
```

`kinetica.NewSQLResult(response)` reads it (see [SQL_API.md](../SQL_API.md)).

## Paging through large results

### Offset and limit

```go
const pageSize = 100
for offset := int64(0); ; offset += pageSize {
    response, err := db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
        Statement: "SELECT * FROM large_table ORDER BY id",
        Offset:    offset,
        Limit:     pageSize,
        Encoding:  "json",
        Options:   map[string]string{},
    })
    if err != nil {
        return err
    }
    // ... process the page ...
    if !response.HasMoreRecords {
        break
    }
}
```

Each page runs the query again. A page may hold fewer records than asked when the server caps it at its
`max_get_records_size`: move the offset on by the records received to lose none.

### A paging table

With `paging_table` (or `paging_table_ttl`), the server keeps the materialized results of the query, of a
GROUP BY or a join for example, in a paging table between pages. Sending the same statement with the same
`paging_table` reads the next pages from the table, in the query's order, without running the query again:

```go
options := map[string]string{
    "paging_table":     "my_schema.my_paging_table",
    "paging_table_ttl": "5", // minutes
}
first, err := db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
    Statement: query, Offset: 0, Limit: 100, Encoding: "json", Options: options,
})
next, err := db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
    Statement: query, Offset: 100, Limit: 100, Encoding: "json", Options: options,
})
```

**The caller owns the paging table** (`PagingTable` of the response) and the tables of
`Info["result_table_list"]`: clear them when done, or let their TTL expire.

```go
for _, table := range tables {
    _, err := db.ClearTable(ctx, &kinetica.ClearTableRequest{
        TableName: table,
        Options:   (&kinetica.ClearTableOptions{NoErrorIfNotExists: true}).ToMap(),
    })
}
```

`(*kinetica.SQLClient).ClearResultTables` does this for a result.

## DDL, UPDATE and DELETE

```go
"CREATE TABLE employees (id INT NOT NULL, name VARCHAR(100), dept VARCHAR(50), salary DOUBLE, PRIMARY KEY (id))"
"ALTER TABLE employees ADD COLUMN hire_date LONG"
"DROP TABLE IF EXISTS temp_table"
"UPDATE employees SET salary = salary * 1.10 WHERE dept = 'Engineering'"
"DELETE FROM employees WHERE id > 1000"
```

`CountAffected` gives the records updated or deleted, and 1 for a table created.

## Options

| Option | Meaning |
|--------|---------|
| `query_parameters` | The statement's parameters as JSON, a row or an array of rows, instead of binary `Data` |
| `update_on_existing_pk` | `true`: a record whose primary key collides replaces the existing one |
| `ignore_existing_pk` | `true`: a record whose primary key collides is dropped without error (when not updating) |
| `paging_table` | The table to keep the results in between pages |
| `paging_table_ttl` | The paging table's TTL in minutes; -1 for none. Also makes a paging table |
| `ttl` | The TTL in minutes of the query's intermediate result tables |
| `current_schema` | The default schema of the statement |
| `distributed_joins`, `distributed_operations` | `true`: allow distributed joins or operations |
| `cost_based_optimization`, `rule_based_optimization`, `parallel_execution`, `plan_cache`, `results_caching`, `ssq_optimization` | `false` turns the optimization off |

`kinetica.ExecuteSqlOptions` holds the options as fields; its `ToMap` sends only those that differ from the
server's defaults, and `ExtraOptions` any others. `kinetica.SQLHints.ToOptionsMap` returns the hints set.

## Response fields

| Field | Meaning |
|-------|---------|
| `CountAffected` | Records inserted, updated or deleted |
| `TotalNumberOfRecords` | The query's records in all, before offset and limit (-1 for DDL) |
| `HasMoreRecords` | Whether records remain after this response's |
| `JsonEncodedResponse` | The records, for the `json` encoding |
| `BinaryEncodedResponse`, `ResponseSchemaStr` | The records and their Avro schema, for the `binary` encoding |
| `PagingTable` | The paging table made, if any: clear it when done |
| `Info` | More information, such as `count` and `result_table_list` |

## Best practices

1. Pass values as `query_parameters`, or through `SQLHints`, rather than building them into statements:
   never build a statement from untrusted input.
2. Use a paging table for large materialized results, set its TTL, and clear it when done.
3. Check `HasMoreRecords`, and move the offset on by the records received.
4. Use the `json` encoding to read records easily, and `binary` for large transfers.
5. Check `CountAffected` after DML.
