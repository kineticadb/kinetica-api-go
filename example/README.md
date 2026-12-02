# Kinetica Go API Examples

Each directory here is a program that shows one part of the Kinetica Go API.
They are built with the module, so they always use the API in this
repository.

## Prerequisites

- Go 1.26 or later.
- A running Kinetica server. The shard-aware examples (the BulkInserter ones,
  `record_retriever`) route to the worker ranks only when the server has
  multi-head ingest on; otherwise they send everything to the head node.
- `shard_key_computation` needs no server.

## Configuration

The examples read the connection from these variables:

| Variable | Default |
|----------|---------|
| `KINETICA_URL` | `http://localhost:9191` (`http://127.0.0.1:9191` for `create_table`, `bulk_inserter` and `bulk_inserter_mt`) |
| `KINETICA_USERNAME` | `user` |
| `KINETICA_PASSWORD` | `password` |

`load_generator` reads `KINETICA_USER` in place of `KINETICA_USERNAME`; see its
[README](load_generator/README.md). Several examples take more variables, listed
below and at the top of their source.

## Building and Running

Run one example from the repository root:

```bash
go run ./example/sql_client
```

Or build them all into `example/bin`, and run every one but `load_generator`
and `orig_examples`:

```bash
./example/build_examples.sh
./example/run_examples.sh
```

`build_examples.sh` runs `go mod edit` and `go mod tidy` on the repository's
`go.mod`.

## The Examples

### Types and Tables

#### 1. create_type

Creates a type three ways: with a `TypeBuilder` and `Type.Create`; from a Go
struct described by `kinetica` tags (`NewTypeFromStruct`); and from an Avro
record definition and column properties, with `CreateTypeRaw`.

#### 2. has_type

Checks whether types exist, with `HasType`.

#### 3. has_table

Checks whether tables exist, with `HasTable`.

#### 4. create_table

Creates a type with `CreateTypeRaw`, then a table of it with
`CreateTableRawWithOpts`, and both at once with `CreateTableWithType`.

#### 5. clear_table

Drops the `employees` table with `ClearTable` (`/clear/table` drops a table,
its records with it). **This cannot be undone.**

#### 6. complete_workflow

Creates a schema, a type and a table, checks that the type and the table
exist, and drops the table with `ClearTable`.

### Records

#### 7. insert_and_get_records_binary

Records in binary (Avro) encoding:

- a type from a Go struct, and a table of it;
- records inserted as structs (`InsertRecordsTyped`) and read back into structs
  (`GetRecordsTyped`), filtered, sorted and paged;
- records of a type known only at runtime (`GenericRecord`), and SQL results
  (`ExecuteSqlTyped`).

#### 8. insert_and_get_records_json

Records as JSON text: inserted as a JSON array
(`InsertRecordsFromJSONWithOptions`) and read back as one (`GetRecordsJSON`,
`GetRecordsJSONWithOptions`), filtered, sorted and paged.

### SQL

See [SQL_API.md](../SQL_API.md) for the SQL API, and
[EXECUTE_SQL_GUIDE.md](EXECUTE_SQL_GUIDE.md) for the `/execute/sql` endpoint.

#### 9. execute_sql

The `/execute/sql` endpoint itself, with JSON-encoded responses:

- tables made with SQL DDL, in a schema of the example's own;
- single and multiple rows inserted with `query_parameters`, and an upsert;
- queries filtered, aggregated, grouped and ordered;
- paging with offset and limit, and with a paging table cleared when done;
- UPDATE and DELETE.

#### 10. sql_client

SQL with parsed results, through `SQLClient`:

- DDL and DML, and the records they affected;
- a scalar, a column, rows and structs read from an `SQLResult`, and columns
  read by the server's names;
- an upsert with `SQLHints`;
- `ExecutePaginated`, `ExecuteAll`, and a paging table cleared with
  `ClearResultTables`;
- `SQLError`s.

#### 11. sql_query

`Execute`, which runs a statement, and `Query`, which reads a query's records:

- `Execute` and `ExecuteWithParameters`, with text and value parameters;
- `QueryWithParameters` read with a range loop, and closed;
- an `SQLIterator` reading a result a batch at a time;
- an INSERT statement turned into `GenericRecord`s with `ParseInsertStatement`
  and `ParseSQLValue`.

#### 12. sql_batching

Bulk loading with plain SQL INSERTs, through `BatchingSQLClient`:

- INSERT statements run in a loop, batched through the `BulkInserter`;
- a query among them, which sees every record so far;
- upserts with `SQLHints`;
- `BatchingStats`, and a `BatchingFlushError` for records the table refuses.

### BulkInserter

See [the BulkInserter section of the README](../README.md#bulkinserter) for
how the `BulkInserter` works.

#### 13. bulk_inserter

A million records inserted into a fresh table, with a timed flush, a batch
listener, the backpressure metrics while it runs, and the error queue read at
the end.

#### 14. bulk_inserter_mt

A benchmark: producer goroutines insert struct records concurrently. It
starts a `pprof` server.

| Flag | Default | Meaning |
|------|---------|---------|
| `-threads` | 4 | Producer goroutines |
| `-workers` | 8 | Flush workers |
| `-batch` | 20000 | Records per batch |
| `-table` | `bulk_inserter_multithread_struct` | The table, dropped and made again |
| `-pprof` | `localhost:6060` | The `pprof` server's address; empty for none |
| `-mode` | `routing-map` | How records are routed: `routing-map` (`InsertStruct`, the key given in a map), `tags` (`Insert`, the key read from the struct) or `batch` (`InsertBatchOf`) |

```bash
go run ./example/bulk_inserter_mt -threads 8 -workers 12 -batch 50000
```

While it runs, the profiles are at <http://localhost:6060/debug/pprof/>.

#### 15. bulk_insert_mt_json

Producer goroutines hand JSON objects, as text, to a JSON `BulkInserter`
(`NewBulkInserterJSON`): each record goes to the rank of a random shard, and
each batch is sent as one JSON array to the rank's `/insert/records/json`.
Variables: `RECORDS_PER_THREAD` (1000000), `NUM_THREADS` (4), `BATCH_SIZE`
(10000), `NUM_WORKERS` (8).

#### 16. insert_sharded_aware

Shard-aware insert into a table with a composite shard key, the records giving
their own key values as a `ShardKeyExtractor`. Variables: `TOTAL_RECORDS`
(1000000), `NUM_THREADS` (4), `BATCH_SIZE` (50000), `NUM_WORKERS` (16).

#### 17. insert_all_sharded_types

Shard-aware insert of struct records holding each of the 18 types a shard key
can have, their columns and key read from their `kinetica` tags. The variables
are those of `insert_sharded_aware`.

#### 18. bulk_inserter_dashboard

A live console dashboard of a `BulkInserter` in use: a collector reads its
counters, backpressure metrics and errors while a producer inserts through it.
It runs until Ctrl+C, or for `DURATION` seconds when set.

#### 19. bulk_inserter_full_integration

Every feature at work together: several producers, a monitor, in-flight
permits, a batch listener, the error and warning queues, a graceful shutdown
on Ctrl+C, and an account of every record. Variables: `RECORDS_PER_PRODUCER`
(1000000), `NUM_PRODUCERS` (3), `BATCH_SIZE` (10000), `NUM_WORKERS` (8),
`MAX_IN_FLIGHT` (50), `MONITOR_INTERVAL_MS` (500). It exits with 2 if a record
is unaccounted for, and 1 if records failed.

#### 20. load_generator

A configurable load generator. See its [README](load_generator/README.md).

### Shard Keys and Lookups

#### 21. shard_key_computation

How a `RecordKeyBuilder` computes the routing key of a record whose shard key
has all 18 key types, how each type is encoded, and how keys spread over 4, 8,
16 and 32 shards. It needs no server.

#### 22. record_retriever

A `RecordRetriever` fetching records by shard key, each from the worker rank
that holds it.

### KiFS

#### 23. kifs_demo

The KiFS API: directories made, files uploaded and downloaded with progress
listeners, listed and deleted.

### The Released API

#### 24. orig_examples

Calls written against the 7.2.2.0 API: the `ExecuteSqlRaw`,
`ExecuteSQLStructWithOpts`, `ShowTableDDL`, `ShowExplainVerbose...`,
`ShowTableRawWithOpts`, `ShowSystemStatusRaw` and `ShowSystemPropertiesRaw`
helpers, among others. It takes the URL, user name and password as arguments:

```bash
go run ./example/orig_examples http://localhost:9191 user password
```

It creates the tables it uses, replacing any of the same names, in the
`ki_home`, `otel`, `demo` and `MASTER` schemas, and reads
`example/trace_span.csv`, so run it from the repository root. Its record types
are in [model.go](model.go).

## Common Utilities

`example/common` holds `GetConnectionConfig`, which reads the variables above
and returns the URL and the options, with `ByPassSslCertCheck` set:

```go
url, options := common.GetConnectionConfig()
db, err := kinetica.Connect(ctx, []string{url}, options)
if err != nil {
	log.Fatal(err)
}
defer db.Close()
```

Many examples still connect with `kinetica.NewWithOptions`, which is
deprecated: it logs a connection that cannot be made rather than failing.
`Connect` reports it.

## Troubleshooting

- **Connection refused, or `Connectivity check for <url> failed`**: check
  that Kinetica is running at `KINETICA_URL` and the credentials.
- **A type or table already exists**: most examples drop or reuse theirs; run
  `clear_table` or drop it with SQL.
- **Records all go to the head node**: the server has multi-head ingest off, or
  its worker addresses are not reachable from this machine; the client logs a
  warning at connection.
