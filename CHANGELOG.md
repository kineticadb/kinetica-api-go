# Kinetica Go API Changelog


## Version 7.2

### Version 7.2.3 - 2026-12-02

This release adds HA failover and fail-back, multi-head ingest and lookup, typed
records, the `BulkInserter`, SQL clients and KiFS, and generates the whole
endpoint layer from the server's schemas.  The module is now
`github.com/kineticadb/kinetica-api-go/v7`, released as `v7.2.3`.  Code written
against 7.2.2.0 keeps compiling once its imports name the `/v7` module, apart
from the generated types listed under [Migrating from
7.2.2.0](#migrating-from-7220).

#### Added

-   **Connection.**  `Connect` discovers the clusters of an HA ring and their
    worker ranks, fails over between the clusters, and fails back to the primary
    once it is ready, checking it with the connection's own credentials and
    trust settings.  `WorkerList` and `ClusterAddressInfo` report what it
    found; `PingCluster` checks the cluster in use.  With auto-discovery off
    (`SetDisableAutoDiscovery`) no worker ranks are used, after a failover or a
    fail-back either.  A multi-head object built without a worker list starts
    on the worker addresses that answer, and the warning for a cluster that
    cannot give multi-head says why.
-   **Versions.**  `GetServerVersion` reports the server's version and
    `GetAPIVersion` the client's, `7.2.3`.  A server version with no build
    component is read with a build of 0.
-   **Retries.**  A failed request is re-sent to the same server only when the
    server cannot have acted on it (`SetMaxRetries`, default 3); otherwise it
    fails over.  A response that cannot be decompressed is never re-sent; one
    cut off by the connection closing is lost, and re-sent as a lost connection
    is.  A worker rank not yet ready after its cluster comes back is waited
    for, 1 second doubling up to 8.  What a reply says decides before its
    status does, and a reply that rejects the request is reported rather than
    failed over:  a text reply with a status below 500 is a `KindAPI` error
    (`KindUnauthorized` for a 401 or 403), `InsertRecordsFromJSON` returns a
    400 answer as it is, and a JSON answer with a status of 500 or above is an
    error, never an answer.
-   **Options.**  `KineticaOptions` gains a setter and getter for each option:
    connection limits, timeouts, TCP keep-alive, OAuth tokens, extra HTTP
    headers, the HA synchronicity mode, a hostname regex (in Go `regexp`
    syntax; `Connect` refuses look-around, a back-reference, a possessive
    quantifier or an atomic group by name), and the program named in the
    `X-Kinetica-Client` header (`SetClientInfo`; `GetClientHeader` returns the
    header, and `GetUserAgent` is its deprecated alias).
-   **TCP keep-alive.**  On by default, with the operating system's timings;
    `SetTCPKeepIdle`, `SetTCPKeepInterval` and `SetTCPKeepCount` set one, the
    others staying the system's.  A firewall or NAT device that drops an idle
    connection before the system's idle time (7200 seconds on Linux) calls for
    `SetTCPKeepIdle`.
-   **Sessions.**  Each connection is its own session for SQL `#name` temp
    tables, which `Close` drops.  `SetSessionID` shares one session between
    connections; that session is the caller's to drop, with `DropSession`.
-   **TLS.**  Trust stores in PKCS#12, JKS or PEM form:  every trusted
    certificate and each key's own certificate is trusted, not a key's chain.
    A certificate, trust or protocol failure is reported at once; a handshake
    the server cuts off is re-sent, then failed over.
-   **Errors.**  One error type, `*kinetica.Error`, whose kind (`KindAPI`,
    `KindConnection`, `KindExit`, ...) `errors.Is` finds anywhere in a chain,
    and whose `URL`, read with `errors.As`, is the request that failed.  A
    request that failed on every cluster carries no URL; its last attempt,
    with one, is its cause.
-   **The endpoint layer.**  217 endpoints generated from the server's schemas,
    each with typed options (`XOptions`), and their field constants in
    `kinetica/constants`.  `NewEndpoint` and `SubmitRequest` cover any other
    endpoint; `SubmitJSONRequest` posts JSON to the cluster in use and
    `SubmitJSONRequestToURL` to one URL, such as a worker rank's, with no
    failover.  The context's deadline is the request's timeout.
-   **Helpers.**  The SQL, record and insert helpers gain forms that take a
    whole request (`ExecuteSqlMapReq`, `GetRecordsMapReq`,
    `InsertRecordsStructWithOptsReq`, ...), and new ones create types and tables
    and drop tables (`CreateTypeRaw`, `CreateTableWithType`,
    `ClearTableRawWithOpts`).
-   **Records.**  `Type`, `TypeBuilder` and `NewTypeFromStruct` describe a
    record type, `Type.FullDefinition` writes it as JSON, and `GenericRecord`
    holds a record of a type known at runtime, with helpers for vectors,
    arrays, JSON, decimals and date and time text.  `EncodeRecordsWithType`
    encodes structs as records of a given type, each column from the field of
    its name, in any order; a number is converted to its column's type, and
    one that does not fit fails its record.
-   **Typed endpoints.**  `InsertRecordsTyped[T]`, `GetRecordsTyped[T]`,
    `ExecuteSqlTyped` and the like encode and decode records for you.  A
    number that does not fit its field fails the read; one that only loses
    precision is rounded.
-   **JSON records.**  `InsertRecordsFromJSON` and `GetRecordsJSON`.
-   **BulkInserter.**  Shard-aware multi-head ingest of maps, structs,
    `GenericRecord`s or JSON, with background flush workers, HA failover and
    fail-back, and its own retry budget (`SetMaxRetries`, default 7).  A
    struct's fields fill the table's columns by name; one with no field for a
    column is refused.  `Flush` and `Close` return the batches that failed,
    and a closed inserter accepts nothing more.  On a table with a primary
    key, a key's upserts apply in the order they were inserted; a JSON
    inserter keeps that order with one queue, in head-node mode or with a
    single worker rank.  `DrainWarnings` returns `InsertWarning`s, each with
    its cluster's head node URL and, for records that may already have been
    stored, the records.  A record that cannot be routed fails its insert
    with an `*InsertErrors` carrying it.  A table the server refuses to
    describe fails the constructor with `Table '<t>' does not exist or cannot
    be used: <the server's message>`; an outage there is reported as an
    outage.
-   **RecordRetriever.**  Looks records up by key on the worker rank that holds
    them; `RecordKey` and `ShardKeyValue` compute a key's rank.  A lookup
    retried after a failover or a shard mapping update keeps its offset.  On
    a replicated table a lookup's filter chooses its rank, so every page of
    one lookup comes from one rank; a sorted retrieval reads through the head
    node, which alone sorts.  `Lookup` reads a lookup a page at a time in one
    pass (`All`, counted with `Size`), on a replicated table from one rank
    drawn at random with its first page, and fails rather than go on from
    another rank when the routing changes, or a sort is set, during the pass.
-   **SQL.**  `Execute` and `Query` run statements with typed parameters,
    `SQLClient` pages through large results, and `BatchingSQLClient` batches
    INSERT statements through the `BulkInserter`.
-   **KiFS.**  The package `kinetica/kifs` uploads and downloads files, in parts
    when they are large, manages directories, and ingests local files into a
    table.
    -   An upload or ingest resolves its local names before sending anything:
        a name that exists is taken as written, else as a glob pattern (on
        Windows a backslash is a separator, not an escape).  A missing file, a
        pattern matching nothing, an empty or unreadable directory, or two
        files bound for one KiFS path fail the call with a `KindConfig` error
        naming them, and nothing is uploaded; the same file given twice is
        uploaded once.
    -   `KifsDirectoryExists`, `KifsDirectoriesExist` and `KifsFileExists`
        take the home directory as `~`, so an upload to `~` finds it.
    -   `DeleteFilesInDir` refuses an empty name, and with `noErrorIfNotExists`
        passes over a missing directory alone, not a failed request.
    -   A failed upload of files sharing a request names them, in
        `Result.FullFileNames` and in the message (`Failed to upload
        [dir/a.csv, dir/b.csv]: <the error>`).
    -   `SetColumnsToLoad` and `SetColumnsToSkip` send their columns
        comma-separated, in order; a column to load given twice is a
        `KindConfig` error.  `SetForeignKeys` separates keys with semicolons
        and `SetPartitionType` sends uppercase, as the server expects.
    -   The ingest values gain `ErrorHandlingSkip`, `FileTypeGDB` and
        `PartitionTypeSeries`; `DefaultErrorHandlingMode`,
        `DefaultTypeInferenceMode` and `DefaultFileType` name what the server
        does when none is given.
    -   A download with `OverwriteExisting` off skips a file that exists
        locally, with a warning and no `Result`.
    -   `ThreadPoolSize` takes any positive number.
-   **Logging.**  Without a configuration file the client logs to the console
    at INFO, each line with the file and line that logged it (a file's
    `disableCaller`, `callerKey` and `callerEncoder` are honored).
    `SetLogLevel` changes the level at run time, and `KineticaOptions.SetLogger`
    gives a connection its own logger.  TRACE (`zap.DebugLevel - 1`) carries
    each request, JSON response and page of SQL results, no longer at DEBUG.

#### Fixed

-   **A URL's query, fragment or trailing slash no longer breaks request URLs.**
    `http://h:9191?x=1` posted to `/?x=1/show/system/status`, a fragment cut the
    endpoint off, and `http://h:9191/` posted to `//show/...`.
-   **Values over 1 MiB in a response are read.**  A larger string or bytes
    value failed to decode, and the SQL and record helpers returned incomplete
    results without an error.
-   **`ExecuteSQLStructWithOpts[T]` returns only the records.**  It returned as
    many zero values as records ahead of them.
-   **`GetRecordsStructSendChannel` sends each record once, in order.**  It
    could send records out of order or twice, and a record that did not decode
    ended the program.
-   **`ExecuteSqlMap` and `ExecuteSqlStruct` no longer print their results to
    standard output**, and a column whose header repeats is kept, as `<name>_2`,
    where it overwrote the earlier one.
-   **Panics are errors.**  `ShowTableDDL`, `ShowStoredProcedureDDL` and the
    `ShowExplainVerbose` helpers on an unexpected result, and the SQL and record
    helpers given JSON encoding, panicked; they return an error.
    `NewWithOptions` with nil options panicked; it uses the defaults.

#### Security

-   Upgraded `golang.org/x/net` library from v0.21.0 to v0.62.0
    and `golang.org/x/crypto` library from v0.21.0 to v0.59.0, to fix CVEs:
    -   `golang.org/x/net`: CVE-2023-45288, CVE-2024-45338, CVE-2025-22870,
        CVE-2025-22872, CVE-2025-47911, CVE-2025-58190, CVE-2026-25680,
        CVE-2026-25681, CVE-2026-27136, CVE-2026-33814, CVE-2026-39821,
        CVE-2026-42502, CVE-2026-42506, CVE-2026-46600, CVE-2026-78659,
        CVE-2026-78660, CVE-2026-78661, CVE-2026-78663, CVE-2026-78669,
        CVE-2026-97032, CVE-2026-97045.
    -   `golang.org/x/crypto`: CVE-2024-45337, CVE-2025-22869, CVE-2025-47913,
        CVE-2025-47914, CVE-2025-58181, CVE-2026-39827, CVE-2026-39828,
        CVE-2026-39829, CVE-2026-39830, CVE-2026-39831, CVE-2026-39832,
        CVE-2026-39833, CVE-2026-39834, CVE-2026-39835, CVE-2026-42508,
        CVE-2026-46595, CVE-2026-46597, CVE-2026-46598, CVE-2026-56854,
        CVE-2026-56855, CVE-2026-78662.

#### Migrating from 7.2.2.0

##### Import path

The module is `github.com/kineticadb/kinetica-api-go/v7`, versioned as Go
modules are (`v7.2.3`), so change every import of
`github.com/kineticadb/kinetica-api-go/...` to
`github.com/kineticadb/kinetica-api-go/v7/...` and add the module with
`go get github.com/kineticadb/kinetica-api-go/v7`.  The `v0` module path keeps
resolving to 7.2.2.0 and gets no further releases.

##### Deprecated

-   `New` and `NewWithOptions`: use `Connect`, which reports a connection that
    cannot be made.  The old constructors log it and return a client that may
    not work.

    ```go
    // Before: db := kinetica.NewWithOptions(ctx, url, &kinetica.KineticaOptions{Username: "u", Password: "p"})
    db, err := kinetica.Connect(ctx, []string{url}, &kinetica.KineticaOptions{Username: "u", Password: "p"})
    ```

-   `ExecuteSQLStructWithOpts[T]` and `GetRecordsStructWithOpts[T]`: use
    `ExecuteSQLStructs[T]` and `GetRecordsStructs[T]`, which take a `*Kinetica`.
    The old ones are still safe to call.
-   `Schemas` and `AvroSchemas`: each schema is now parsed when its endpoint is
    first used.
-   `ShowExplainVerboseAnalyseSqlStatement`: use
    `ShowExplainVerboseAnalyzeSqlStatement`, the same method under its US
    spelling.

##### Changed generated types

The request and response types are now generated from the schemas, under the
schemas' field names.  The 7.2.2.0 names still compile:

-   **Renamed fields are kept as deprecated mirrors** of the generated ones,
    such as `ExecuteSqlRequest.RequestSchema` beside `RequestSchemaStr` and
    `CreateJobResponse.JobID` beside `JobId`.  Either may be set or read.
-   **The `<Name>RequestOptions` structs** are kept, deprecated and unread; the
    requests take the generated `<Name>Options` structs.
-   **The enum types**, such as `JobStatusEnum`, are now deprecated aliases of
    `string`, so their constants still fit the generated fields.  Their `String`
    methods are gone.
-   **The released options structs** keep their 7.2.2.0 fields and types, and
    gain the schema's other options and `ExtraOptions`.

These four changed, because their 7.2.2.0 types could not carry what the server
sends or expects:

| 7.2.2.0 | 7.2.3 |
|--------|-----|
| `ExecuteSqlRequest.Data []byte` | `Data [][]byte`, the schema's array of bytes, now sent: 7.2.2.0 failed to encode it |
| `InsertRecordsRequest.ListString [][]string` | `ListString []string`, the schema's array of strings |
| `ShowSecurityResponse.ResourceGroups map[string][]string` | `map[string]string`, the schema's map |
| `AggregateGroupByResponse.PagingTable` | gone: the response has no paging table |

##### Behavior changes

-   **Go 1.26 or later is required**, where 7.2.2.0 needed Go 1.20.  With the
    default `GOTOOLCHAIN=auto`, an older `go` command downloads Go 1.26 to
    build; with `GOTOOLCHAIN=local`, upgrade Go first.
-   **Options are sent only when they differ from the server's default.**  A
    struct literal's `false` is still sent where the default is `true`, so an
    `InsertRecordsOptions` literal now also sends
    `enable_inplace_updates=false`, a new option: start from
    `NewDefaultInsertRecordsOptions()` to keep in-place updates.
-   **`NewDefault<Name>Options()` returns the server's defaults.**
    -   `NewDefaultExecuteSqlOptions()` no longer sets `distributed_joins`,
        `distributed_operations` or `paging_table_ttl`.  The SQL helpers that
        take no options (`ExecuteSqlRaw`, `ExecuteSqlMap`, `ExecuteSqlStruct`,
        `ShowTableDDL` and the like) still send them; code that builds its
        options from `NewDefaultExecuteSqlOptions()` must set them to keep
        them.
    -   `NewDefaultShowTableOptions()` no longer asks for sizes and column
        information; `ShowTableRaw` still does.

        ```go
        opts := kinetica.NewDefaultShowTableOptions()
        opts.GetSizes, opts.GetColumnInfo = true, true // the 7.2.2.0 defaults
        _, err := db.ShowTableRawWithOpts(ctx, "my_table", opts)
        ```

    -   `NewDefaultGetRecordsOptions()` sets `FastIndexLookup`, so a lookup with
        an expression now uses the server's default, `true`, where 7.2.2.0 sent
        `false`.
-   **Snappy compresses `/insert/records` and `/update/records` only**, where
    7.2.2.0 compressed every request.  `NewKineticaOptions()` sets `UseSnappy`;
    a literal does not.
-   **No `Authorization` header without credentials.**  7.2.2.0 sent an empty
    username and password.
-   **`InsertRecordsRaw`, `InsertRecordsMap` and `InsertRecordsStruct` send
    nothing when a record does not encode**, and return an error naming it;
    7.2.2.0 sent the batch with that record empty.  A table that does not exist
    fails with `Table <name> does not exist.`
-   **Errors are `*kinetica.Error`s, and their text has changed.**  A server
    error now reads `API error: <message>`; `kinetica.ErrorMessage(err)` gives
    the message alone, and the error's kind tells failures apart.
-   **A connection contacts the server when it is made**, to discover the
    clusters and ranks; `NewWithOptions` made no request.
-   **At most 10 requests per server, and 40 in all, are in flight at once** by
    default; the others wait up to 5 minutes for a free connection.
    `SetMaxConnectionsPerHost` and `SetMaxTotalConnections` raise the limits.
-   **Proxy environment variables are not used.**  `HTTP_PROXY`, `HTTPS_PROXY`
    and `NO_PROXY`, which 7.2.2.0 honored, no longer route requests through a
    proxy.
-   **Timeouts.**  `Timeout` also takes a bare number of milliseconds, and an
    invalid one fails `Connect`.  It bounds the TLS handshake and the wait for a
    response; the connect has its own timeout (`SetServerConnectionTimeout`, 5
    seconds).
-   **URLs are checked when the connection is made.**  A URL with no protocol,
    or an unknown one, fails `Connect` (`no protocol: foo`).
-   **Invalid option values fail `Connect`**, such as a negative timeout or
    retry count, or a connection limit below 1.  The deprecated constructors log
    them and carry on.
-   **The options are copied when the connection is made.**  Changing the struct
    given, or the copy `GetOptions()` returns, no longer changes the connection.
-   **Logging.**  The client no longer prints its log configuration to standard
    output.  Without a configuration file it logs to the console at INFO; a
    program that wants no log output calls `SetLogLevel("OFF")` or gives its
    connections a logger of their own.  It logs requests that get no response
    at ERROR and failovers at WARN.
-   **Tracing.**  Spans come from the tracer `kinetica-api-go`, not
    `kinetica-golang-api`, and a response is recorded on its span only when
    `TraceHTTP` is set.


### Version 7.2.2.0 - 2024-10-15

-   Initial 7.2.2.0 release


### Version 7.2.1.0 - 2024-09-07

-   Initial 7.2.1.0 release


### Version 7.2.0.1 - 2024-03-27

-   Upgraded `golang.org/x/net` library from v0.9.0 to v0.22.0
-   Added runnable example to `examples.go`


### Version 7.2.0.0 - 2024-02-11

-   Initial 7.2 release



## Version 7.1

### Version 7.1.9.1 - 2024-03-27

-   Upgraded `golang.org/x/net` library from v0.9.0 to v0.22.0
-   Added runnable example to `examples.go`


### Version 7.1.9.0 - 2023-08-12

-   Initial release, with the following endpoint calls:

    - `/execute/sql`
    - `/get/records`
    - `/insert/records`
    - `/show/system/properties`
    - `/show/system/status`
    - `/show/table`
