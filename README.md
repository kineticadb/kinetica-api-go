<h3 align="center" style="margin:0px">
	<img width="200" src="https://kinetica-web-assets.s3.us-east-1.amazonaws.com/assets/kinetica_logo_gray.svg" alt="Kinetica Logo"/>
</h3>
<h5 align="center" style="margin:0px">
	<a href="https://www.kinetica.com/">Website</a>
	|
	<a href="https://docs.kinetica.com/">Docs</a>
	|
	<a href="https://join.slack.com/t/kinetica-community/shared_invite/zt-1bt9x3mvr-uMKrXlSDXfy3oU~sKi84qg">Community Slack</a>
</h5>


# Kinetica GOLANG API

- [Overview](#overview)
- [Installation](#installation)
- [Quick Start](#quick-start)
- [Connection Options](#connection-options)
- [Errors](#errors)
- [Calling Endpoints](#calling-endpoints)
- [Types and Records](#types-and-records)
- [Endpoints That Carry Records](#endpoints-that-carry-records)
- [JSON Records](#json-records)
- [BulkInserter](#bulkinserter)
- [RecordRetriever](#recordretriever)
- [SQL](#sql)
- [KiFS](#kifs)
- [Logging](#logging)
- [Running the Tests](#running-the-tests)
- [Further Reading](#further-reading)
- [Support](#support)
- [Contact Us](#contact-us)


## Overview

This project contains the source code of the Go Kinetica API: connection setup,
sessions, HA failover and fail-back, multi-head routing, retries, records, the
`BulkInserter`, SQL clients and KiFS.

- **The whole API**: 217 endpoints, generated from the Kinetica endpoint
  schemas, with typed options, and a generic request API for any other.
- **High availability**: failover across an HA ring of clusters, and
  fail-back to the primary.
- **Multi-head**: a `BulkInserter` and a `RecordRetriever` that send records
  and key lookups straight to the worker rank that owns them.
- **Records**: Go structs described by struct tags, or `GenericRecord`s of a
  `Type` known at runtime, encoded as Avro.
- **SQL, JSON and KiFS**: SQL iteration and an SQL client, JSON records, and
  file upload, download and ingest.
- **TLS**: the system's roots, a trust store (PKCS#12, JKS or PEM), or no check
  at all.

The Kinetica documentation is at <https://docs.kinetica.com/>. For changes
to the client-side API, see [CHANGELOG.md](CHANGELOG.md).


## Installation

The module needs Go 1.26 or later.

```bash
go get github.com/kineticadb/kinetica-api-go/v7
```

```go
import "github.com/kineticadb/kinetica-api-go/v7/kinetica"
```

KiFS is in `github.com/kineticadb/kinetica-api-go/v7/kinetica/kifs`, and the
field constants in `github.com/kineticadb/kinetica-api-go/v7/kinetica/constants`.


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

	options := kinetica.NewKineticaOptions().
		SetUsername("admin").
		SetPassword("password")
	db, err := kinetica.Connect(ctx, []string{"http://localhost:9191"}, options)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	fmt.Println("Connected to", db.GetURL(), "version", db.GetServerVersion())

	resp, err := db.HasTable(ctx, &kinetica.HasTableRequest{TableName: "ki_home.my_table"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("exists:", resp.TableExists)
}
```

`Connect` discovers the clusters of the HA ring and the worker ranks of each,
fails over from a first cluster that is down or draining, and reads the server
version. It fails if no server answers (`Connectivity check for <url> failed:
...`), if a URL is invalid (`no protocol: foo`), if an option has an invalid
value, or if a trust store cannot be read. Each string in `urls` may hold
several comma-separated URLs; spaces around them are ignored. The connection is
made through the URL it was given, even where the cluster advertises another
address for its head rank, so a proxy or port forward in front of the server is
not bypassed. `nil` options means `NewKineticaOptions()`. The context bounds the
construction only.

A `*Kinetica` is safe for concurrent use. `PingCluster(ctx)` checks that the
cluster in use answers, failing over while it does not.

**Sessions and `Close`.** Each connection is its own session for SQL `#name`
temp tables: every request carries its ID in `X-Kinetica-Session`, a header the
caller cannot set. `Close` drops the session's temp tables, once a response has
reported the session used, then stops the fail-back poller and closes the idle
connections. A connection that is never closed has its session dropped when it
is garbage collected, on a best-effort basis. A closed connection cannot be
used: every request then fails, with `... due to: Connection pool shut down`.
Pings still go out.

To share one session's temp tables among several connections, give each the
same ID with `KineticaOptions.SetSessionID`. That session is the caller's to
drop, with `DropSession` on any connection given it; neither `Close` nor
garbage collection drops it. A session ID may contain only letters, digits and
`-`, as a UUID does.

`New`, `NewWithOptions` and `NewWithMultipleURLs` still work, but are
deprecated: they never fail, and on failure, an invalid option included, log
the error and return a client that may not work.


## Connection Options

`NewKineticaOptions()` returns the defaults. Each option has a chainable setter
and a getter. The fields released before the setters (`Username`, `Password`,
`UseSnappy`, `ByPassSslCertCheck`, `TraceHTTP`, `Timeout`, `LogConfigFile`) can
also be set directly. A literal such as `&kinetica.KineticaOptions{Username:
"u", Password: "p"}` gets the defaults for every option it does not set, except
that `UseSnappy` stays `false`. The setters cannot fail, so `Connect` checks the
values: an invalid one fails it, with a message such as `maxRetries must be
greater than or equal to zero.`

```go
options := kinetica.NewKineticaOptions().
	SetUsername("admin").
	SetPassword("password").
	SetTimeoutDuration(30*time.Second).                 // request timeout; 0 is none
	SetServerConnectionTimeout(5*time.Second).          // connect timeout
	SetPrimaryURL("http://cluster1:9191").              // the HA ring's primary
	SetHAFailoverOrder(kinetica.HAFailoverOrderRandom). // default: sequential
	SetTrustStoreFilePath("/path/to/truststore.jks").
	SetTrustStorePassword("changeit").
	SetClientInfo("my-app", "1.0")
```

| Option | Default | Notes |
|--------|---------|-------|
| `Username`, `Password` | none | Basic authentication. With neither set, no `Authorization` header is sent |
| `SetOAuthToken` | none | Sent as `Bearer <token>`, in place of the username and password |
| `SetHTTPHeaders`, `AddHTTPHeader` | none | Sent with every request. See below |
| `SetClientInfo(name, version)` | none | Your program, first in the `X-Kinetica-Client` header that identifies the client to the server |
| `SetPrimaryURL` | none | The URL or host name of the HA ring's primary cluster |
| `SetHAFailoverOrder` | `HAFailoverOrderSequential` | `HAFailoverOrderRandom` shuffles the clusters, keeping the primary first |
| `SetDisableFailover` | `false` | Never switch clusters |
| `SetDisableAutoDiscovery` | `false` | Use the URLs as given, head node only: no HA ring and no multi-head |
| `SetHostnameRegex` | none | Selects the addresses of every cluster and rank; matches the start of a host name or IP, so `172\.17\.` selects that range |
| `SetHostManagerPort` | 9300 | Used where the deployment publishes no host manager URL and httpd is not in use; at the default, the port the server reports is used |
| `SetFailbackPollingInterval` | 5 s | How often the primary is checked after a failover; at least 1 s |
| `SetInitialConnectionAttemptTimeout` | 0 | How long `Connect` retries discovery, waiting 1 minute, then twice as long each time. With 0, a failed discovery is not retried: the URLs are then used as given |
| `Timeout`, `SetTimeout`, `SetTimeoutDuration` | none | The request timeout. `Timeout` takes a Go duration (`"30s"`) or a number of milliseconds |
| `SetServerConnectionTimeout` | 5 s | The connect timeout, applied to each address of a host in turn |
| `SetMaxTotalConnections` | 40 | Requests in flight across all hosts |
| `SetMaxConnectionsPerHost` | 10 | Requests in flight to one host (`host:port`); also the idle connections kept per host |
| `SetMaxRetries` | 3 | Re-sends of a request to the same server, as the request retry rules say: at once, a request that could not be sent in full (a connect that times out included) or that draws a busy 502, 503 or 504; after a wait of 1 second, doubling up to 8, one a worker rank refuses because its HA client is not ready (`[HA] Unavailable: Producer not available` or `Consumer not created`, whatever the status); one lost after it was written in full only for the client's own reads and the file listings; never a server state |
| `SetTCPKeepAlive` (+ `Idle`, `Interval`, `Count`) | on, with the system's timings | A timing set applies; one left unset is the system's |
| `UseSnappy` | `true` | Snappy-compresses `/insert/records` and `/update/records` requests, and nothing else |
| `ByPassSslCertCheck` | `false` | Accepts any server certificate |
| `SetTrustStoreFilePath`, `SetTrustStorePassword` | none | See TLS below |
| `TraceHTTP` | `false` | Records each HTTP exchange in the request's OpenTelemetry span |
| `LogConfigFile` | `./kinetica/log_config.yaml` | See [Logging](#logging) |
| `SetLogger` | none | A `*zap.Logger` of the connection's own, in place of the shared one; see [Logging](#logging) |

`String()` prints the options with the passwords and the token masked.

**Authentication and headers.** Basic credentials come from the username and
password, or from a `Basic` `Authorization` header among the HTTP headers. An
OAuth token replaces both. The headers the client sets itself (`Authorization`,
`Content-type`, `X-Kinetica-Client`, `X-Kinetica-Group` and
`X-Kinetica-Session`, in any case) are not sent from the options. A `User-Agent`
is sent as given, like any other header; with none, Go's HTTP client sends its
own. An `X-Kinetica-Group` header among them sets the HA synchronicity mode the
connection starts with, given as its wire value (`REPL_SYNC`), its constant name
(`SYNCHRONOUS`) or the value without `REPL_` (`sync`), in any case; an unknown
mode fails `Connect`. `SetHASyncMode` changes it later. `Kinetica.AddHTTPHeader`
and `RemoveHTTPHeader` change the other headers later. Every request asks for a
compressed response (`Accept-Encoding: gzip, deflate, x-gzip`), unless the
caller set that header; a compressed response is decompressed.

**HA.** Give the head node of one cluster, and the client discovers the rest of
the ring from it, or give several:

```go
db, err := kinetica.Connect(ctx, []string{"http://cluster1:9191", "http://cluster2:9191"}, options)
```

A request that cannot be served (the server is unreachable, exiting, offline or
draining, a worker rank's HA client is still not ready once the re-sends are
spent, the server answers 500, 502, 503 or 504, or its response breaks off or
cannot be read) fails over to the next usable cluster. An API error (the server
refused the request) and a 401 or 403 never fail over. The primary is the
cluster `SetPrimaryURL` names, or else the one cluster the given URLs belong to.
After a failover moves the connection off it, a poller checks it every
`FailbackPollingInterval`, with the connection's own credentials (username and
password, or OAuth token) and trust settings; once it is running, has drained
its HA queues and answers a query, the poller switches the connection back to it
at once.
`GetURL`, `GetNumClusterSwitches`, `GetHARingInfo` and `IsMultiHeadAvailable`
report the state. `SetHASyncMode(kinetica.HASyncModeSynchronous)` sends an HA
synchronicity override (`X-Kinetica-Group`) with every request.

A failover can repeat a write. A response that breaks off can come after the
server applied the request, so `/insert/records` may then be applied on two
clusters.

**TLS.** An `https` URL is verified against the system's roots. A trust store
replaces them: a PKCS#12 or JKS file, or a PEM file of certificates. Of a
PKCS#12 or JKS file every entry is trusted: each trusted certificate, and the
certificate of each key (the key's own, not the chain that signs it). It is used
when both its path and its password are given. A server is trusted if its own
certificate is in the store or its chain leads to one in it, and its name is not
checked. `ByPassSslCertCheck` accepts any certificate (logged once, at `debug`).
A certificate, trust or protocol failure is a `KindConfig` error carrying advice
on fixing it, and is never re-sent or failed over. A server that closes or
resets the connection during the TLS handshake is treated as a connection that
could not be made: re-sent up to `SetMaxRetries`, then failed over.

**Timeouts.** `Timeout` bounds the TLS handshake, the wait for the response once
the request is written, and each wait for more of the response body. It does not
bound the TCP connect, which the connect timeout (`SetServerConnectionTimeout`)
alone bounds, nor writing the request, nor a body that keeps arriving. A connect
or a response that does not come in time counts as an unreachable server: the
request is retried, then failed over. A body that stalls is failed over. A
request waits up to 5 minutes for a free connection under the connection limits,
and then fails. A `BulkInserter` running more than 10 flush workers against one
rank queues the rest here: raise `MaxConnectionsPerHost` and
`MaxTotalConnections` to match. A pooled connection is used for one minute at
most, and closed after 100 seconds idle. A ping waits its own timeout for
everything, the connect included: `PingWithTimeout`'s, `Timeout` for `Ping` and
`PingCluster`, and 5 seconds for `IsKineticaRunning`. A quick status check
(discovery, failover, a multi-head probe) waits 2 seconds for the response, and
for each read of its body.

**Contexts.** Every call takes a `context.Context`. A context that has ended
fails the call at once with a `KindConnection` error that wraps the context's
error, so `errors.Is(err, context.Canceled)` holds. It is never retried or
failed over, and it stops a failover in progress.


## Errors

Client calls return a `*kinetica.Error`, which carries a kind, a message and
an optional cause:

| Kind | Meaning | Fails over |
|------|---------|------------|
| `KindAPI` | The server refused the request (an `ERROR` status), or a gateway did with a text page | No |
| `KindUnauthorized` | The server answered 401 or 403 | No |
| `KindConnection` | Not sent (after `Close` too), no response in time, or the context ended | Yes |
| `KindExit` | The server is exiting, offline or draining, answered 500, 502, 503 or 504, or reset the connection while the response was read | Yes |
| `KindHTTP` | The response could not be read: empty, not a Kinetica response, or ended early | Yes |
| `KindConfig` | Invalid parameters or options, missing permissions, TLS and trust store failures | No |
| `KindAvro` | A request or record could not be encoded | No |
| `KindHostnameRegexFailure` | The hostname regex matched none of a cluster's addresses | No |
| `KindFailoverDisabled`, `KindHAUnavailable` | A switch was needed but failover is disabled, or every cluster was tried | No |
| `KindCaused` | An error reported in terms of the one that caused it | No |
| `KindInternal` | An internal client error | No |

A request that gets no response fails with `Error submitting endpoint <url>
request after <N>ms due to: dial tcp 10.0.0.1:9191: connect: connection
refused`, `<N>` counting every retry. When failover gives up, the request fails
with a `KindConnection` error that names both failures, such as `Connection
error: Error submitting endpoint <url> request after <N>ms due to: ...; Failover
is disabled!`. A message about a value names its Go type, or gives the Go
error's own text (`value true (a bool) cannot be cast ...`, `index out of range
[9] with length 4`).

- `err.Error()` gives the kind, then the message: `API error: Table 't' does not exist`.
- `Message()` gives the message alone. `kinetica.ErrorMessage(err)` does the
  same for any error.
- `errors.Is(err, kinetica.KindExit)` finds a kind anywhere in the error's chain.
- `kinetica.KindOf(err)` gives the kind of the outermost `*Error`, which is what
  the client decides failover by. Its `String()` is the kind's name (`API`).
- `kinetica.RootCause(err)` follows a `KindCaused` chain to the error that
  failed.

```go
_, err := db.ShowTable(ctx, &kinetica.ShowTableRequest{TableName: "no_such_table"})

var kerr *kinetica.Error
switch {
case err == nil:
case errors.Is(err, kinetica.KindUnauthorized):
	log.Print("check the credentials")
case errors.As(err, &kerr) && kerr.Kind == kinetica.KindAPI:
	log.Print("the server refused it: ", kerr.Message())
default:
	log.Print(err) // the kind, then the message: "Connection error: ..."
}
```

`SQLClient` and `SQLResult` return an `*kinetica.SQLError`, which unwraps to the
client's `*Error`. The `BulkInserter` queues an `InsertError` for each failure,
which unwraps to its cause, and its `Flush` and `Close` return an
`*InsertErrors` for the batches that failed.


## Calling Endpoints

Every endpoint is a method taking a context and a request struct, named after
the endpoint's schema: `/show/table` is `ShowTable`, `/aggregate/groupby` is
`AggregateGroupBy`.

```go
func (kinetica *Kinetica) ShowTable(ctx context.Context, req *ShowTableRequest) (*ShowTableResponse, error)
func (kinetica *Kinetica) ShowTableFromURL(ctx context.Context, url string, req *ShowTableRequest) (*ShowTableResponse, error)
```

- `ShowTable` sends to the cluster in use and fails over through the HA ring.
  The host manager endpoints (`/admin/add/host`, `/admin/alter/host`,
  `/admin/remove/host`, `/admin/show/alerts` and `/admin/switchover`) are sent
  once to the host manager of the cluster in use, with no failover.
- `ShowTableFromURL` sends to the given head node or worker rank, with no
  failover. The URL excludes the endpoint path: `http://worker1:9192`.
- A nil `Options` map sends no options.

**Options.** Each endpoint with an options map has an options struct with a
typed field per option, and `ExtraOptions` for any key it has no field for.
`NewDefault<Name>Options()` sets every option to its server default, and
`ToMap()` sends only the options that differ from it, then `ExtraOptions`:

```go
opts := kinetica.NewDefaultShowTableOptions() // every option at its server default
opts.GetSizes = true                          // sent as get_sizes=true
opts.ExtraOptions = map[string]string{"get_cached_sizes": "true"}

resp, err := db.ShowTable(ctx, &kinetica.ShowTableRequest{
	TableName: "my_table",
	Options:   opts.ToMap(), // only get_sizes and get_cached_sizes are sent
})
```

Start from `NewDefault<Name>Options()`. A struct literal leaves every `bool` at
`false`, which `ToMap` sends as `"false"` for an option whose server default is
`true`. A field is a `bool` for a true/false option, an `int64` for a TTL, and a
`string` otherwise; an empty string, or a TTL of 0, is not sent. A request that
names the encoding of its records has `New<Name>Request()`, which sets it to
`binary`.

**Constants.** The package `kinetica/constants` holds the string constants of
every request's and response's fields. A name joins the type, the field and the
value, such as `constants.GetRecordsRequestEncodingBinary`; the column
properties are `Column<Value>`, such as `constants.ColumnPrimaryKey`.

```go
options := map[string]string{
	constants.GetRecordsRequestOptionsSortOrder: constants.GetRecordsRequestOptionsDescending,
}
```

**The released helpers.** The helpers released before the generated layer
remain, built on it: `ExecuteSqlRaw`, `ExecuteSqlMap`, `ExecuteSqlStruct`,
`GetRecordsRaw`, `GetRecordsMap`, `GetRecordsStruct`,
`GetRecordsStructSendChannel`, `InsertRecordsRaw`, `InsertRecordsMap`,
`InsertRecordsStruct`, `ShowSystemPropertiesRaw`, `ShowSystemStatusRaw`,
`ShowTableRaw`, `ShowTableDDL`, `ShowStoredProcedureDDL`,
`ShowExplainVerboseSqlStatement` and the rest, with the `WithOpts` forms of
those that take options.

**Any other endpoint.** The generic request API is for an endpoint the generated
layer does not cover, such as one a newer server adds. An `Endpoint` names the
path and the Avro schemas of the request and of the response's data; requests
and responses are structs with `avro` tags, or maps:

```go
endpoint, err := kinetica.NewEndpoint("/show/system/status",
	`{"type":"record","name":"show_system_status_request","fields":[
		{"name":"options","type":{"type":"map","values":"string"}}]}`,
	`{"type":"record","name":"show_system_status_response","fields":[
		{"name":"status_map","type":{"type":"map","values":"string"}},
		{"name":"info","type":{"type":"map","values":"string"}}]}`)
if err != nil {
	return err
}
status := map[string]any{}
if err := db.SubmitRequest(ctx, endpoint, map[string]any{"options": map[string]string{}}, &status); err != nil {
	return err
}
fmt.Println(status["status_map"])
```

| Method | Sends |
|--------|-------|
| `SubmitRequest(ctx, endpoint, req, resp)` | To the cluster in use, failing over as the generated methods do |
| `SubmitRequestToHM(ctx, endpoint, req, resp)` | Once to the host manager of the cluster in use |
| `SubmitRequestRaw(ctx, url, endpoint, req, resp)` | Once to a given head node or worker rank |
| `SubmitJSONRequest(ctx, path, payload)` | A JSON payload to the cluster in use, failing over; returns the answer as a map, whatever its status |
| `SubmitJSONRequestToURL(ctx, url, payload)` | A JSON payload to exactly the URL given, such as a worker rank's, with no failover |

An empty JSON payload is a request with no body.  The context's deadline is a
request's timeout.


## Types and Records

A `Type` is the metadata of a record type: its label and columns. Make one from
a Go struct, with a `TypeBuilder`, from a type schema, or from an existing
table:

| Constructor | From |
|-------------|------|
| `NewTypeFromStruct[T](label)` | The fields of struct type `T` |
| `NewTypeBuilder(label)...Build()` | Columns added one by one |
| `NewType(label, columns...)` | Columns made with `NewColumn` |
| `NewTypeFromSchema(label, typeSchema, properties)` | An Avro type schema and column properties |
| `NewTypeFromTable(ctx, db, table)` | A table's type, read with `/show/table` |
| `NewTypeFromTypeID(ctx, db, typeID)` | A type ID, read with `/show/types` (`Type <id> does not exist.`) |
| `NewTypeFromDynamicSchema(schema, data)` | A dynamic response, such as `/execute/sql`'s |

`t.Create(ctx, db)` creates the type on the server and returns its ID, or the
ID of an identical type that exists.

**Structs.** Each exported field is a column, named and given properties by
its `kinetica` tag (`"name,property,..."`, or `"-"` to leave it out), else by
its `avro` tag, else by the field's name. A pointer field is nullable, `nil`
being null.

```go
type Employee struct {
	ID     int32    `kinetica:"id,primary_key"`
	Name   string   `kinetica:"name,char64"`
	Salary *float64 `kinetica:"salary"`
	Hired  int64    `kinetica:"hired,timestamp"`
	Note   string   `kinetica:"-"`
}

employeeType, err := kinetica.NewTypeFromStruct[Employee]("employee")
if err != nil {
	return nil, err
}
typeID, err := employeeType.Create(ctx, db)
if err != nil {
	return nil, err
}
tableOptions := kinetica.NewDefaultCreateTableOptions()
tableOptions.NoErrorIfExists = true
_, err = db.CreateTable(ctx, &kinetica.CreateTableRequest{
	TableName: table,
	TypeId:    typeID,
	Options:   tableOptions.ToMap(),
})
```

| Go field | Column |
|----------|--------|
| `bool`, `int32`, `uint8`, `uint16` | int |
| `int8`, `int16` | int, with the `int8` or `int16` property |
| `int`, `int64`, `uint`, `uint32`, `uint64` | long |
| `float32` | float |
| `float64` | double |
| `string` | string |
| `[]byte` | bytes |

An `int8` or `int16` field's column has the `int8` or `int16` property, unless
the field's tag gives the column a type. No other property is implied by a Go
type: a `bool` field is an int column unless its tag gives it the `boolean`
property, and a timestamp needs `timestamp`. A tag cannot carry `decimal(p,s)`,
since tags are split on commas: make such a column with `NewColumn` and add it
with `NewType` or `TypeBuilder.AddColumn`.

Records are read into a struct column by column: each column into the field of
its name, matched exactly, then in any case, then by the column's Avro field
name. A column that no field matches fails the read, with `Column x has no match
in T.`; a field that no column matches keeps its zero value. A number is
converted to its field's type where it fits: an integer too large for the field,
or a double too large for a `float32` field, fails the read rather than wrap or
become an infinity. A double that only loses precision is rounded, and an
infinity or a NaN is kept.

**TypeBuilder.** `PrimaryKey`, `ShardKey` and `Nullable` apply to the column
added last:

```go
kinetica.NewTypeBuilder("employee").
	AddIntColumn("id").PrimaryKey().
	AddStringColumn("name").
	AddDoubleColumn("salary").Nullable().
	AddTimestampColumn("hired").
	Build()
```

**GenericRecord.** A record of a `Type` known only at runtime. Values are put by
index or by name, and read back with typed getters (`Int`, `Long`, `Double`,
`Str`, `Bytes`, `Bool`, ... and their `ByName` forms) or as a `Value`:

```go
record := employeeType.NewRecord()
err := errors.Join(
	record.PutByName("id", int32(7)),
	record.PutByName("name", "Ada"),
	record.PutNullByName("salary"),
	record.PutByName("hired", time.Now().UnixMilli()),
)
if err != nil {
	return err // a column the type does not have: Field 'nmae'' does not exist.
}

name, _ := record.StrByName("name")
fmt.Println(name, record) // Ada {"id":7,"name":"Ada","salary":null,...}
```

A put to a column the type does not have fails (`Field 'nmae'' does not exist.`
for a name, `index out of range [9] with length 4` for an index), and so does a
value a record cannot hold, such as a struct; the record is then unchanged.
`Equal` compares records, types, columns and values: a type by its label and
columns, not its type ID, and a float by its bits, so NaN equals NaN and 0.0
does not equal -0.0.

Values are converted to their columns as they are encoded. A number goes into
any numeric column, converted to the column's type (a long in an int column is
truncated). A string goes only into a string column, and bytes only into a bytes
column. A nullable column takes only its own type, or null. A Go `bool` goes
into no column, a boolean column included: put 1 or 0 into a boolean column (a
struct's `bool` field is written as 1 or 0). A value its column cannot take
fails that record, naming the value's Go type, such as `Could not encode object:
value true (a bool) cannot be cast to expected type int at type_name.c`.

**Record helpers.** `GenericRecord` writes and reads the columns whose values
have a form of their own, each by index or by name:

```go
// A record with vector(3), array(int), json, decimal(10,2) and datetime columns
err := errors.Join(
	record.PutVectorByName("embedding", []float32{1.5, -2, 3.25}),   // its dimensions are checked
	record.PutArrayByName("scores", []int32{1, 2, 3}),               // [1,2,3]
	record.PutJSONByName("attrs", map[string]any{"k": 1, "s": "v"}), // {"k":1,"s":"v"}
	record.PutDecimalByName("price", 12.5),                          // "12.5", never rounded
	// "2024-03-15 04:50:30.500", converted to UTC
	record.PutDateTimeByName("seen", "2024-03-15T10:20:30.5+05:30", time.UTC),
)
if err != nil {
	return err
}

vector, _ := record.GetVectorByName("embedding") // []float32{1.5, -2, 3.25}
scores, _ := record.GetArrayByName("scores")     // []*int32
attrs, _ := record.GetJSONByName("attrs")        // map[string]any
```

- `PutVector` takes a `[]float32` or its JSON text, and fails on the wrong
  dimensions (`Unmatched vector dimensions: found 2 but expected 3`).
- `PutArray` and `PutJSON` write a value as JSON text; `GetArray` reads the
  items by the column's item type (`Column.ArrayType`), and `GetJSON` an object.
- `PutDecimal` takes a number and sets it at the column's scale, failing with
  `Rounding necessary` where that would round it.
- `PutDateTime` reads a date, time or datetime in any of several forms (year,
  month and day in any of three orders, with `-`, `/` or `.`; an optional time,
  fraction, offset or zone ID), and converts a text with an offset or zone to
  the offset in effect in the zone given (the local zone for `nil`) at that
  instant, daylight saving included, a time at the instant it names today.
- `Column` reports what such a column holds: `IsVector`, `VectorDimensions`,
  `IsArray`, `ArrayType`, `IsDecimal`, `HasDefault` and `Default`.

**Encoding records.** `EncodeGenericRecord`, `EncodeGenericRecords` and
`EncodeRecords[T]` give the Avro binary form of records: what a request's list
of records takes, such as `ExecuteSqlRequest.Data`. `DecodeGenericRecord` and
`DecodeGenericRecords` read them back. A record's `String()` is its Avro JSON
form.

`EncodeRecords[T]` writes a struct by its own type, so its fields must be the
table's columns, in order and of their types. `EncodeRecordsWithType[T]` takes
the type to write the records as, a table's say, and writes each column from the
field of its name, matched as records are read. The fields may then be in any
order, and of other numeric types than their columns: a number is converted to
its column's type, and one that does not fit fails its record rather than wrap
(a whole number beyond an int column's range, a floating point number beyond an
int or long column's once its fraction is dropped, a `float64` beyond a float
column's). A column that no field matches fails the call, with `Column x has no
match in T.`, a nullable column included; a field that no column matches is not
written. A `BulkInserter`, which knows its table's type, writes structs the same
way.

The connection keeps the types it has seen by type ID. `/create/type`,
`/show/table` and `/show/types` responses add the types they describe.
`AddKnownType` and `AddKnownTypeFromTable` set one explicitly.


## Endpoints That Carry Records

The endpoints that send or return records have a form that encodes or decodes
them, next to the generated form, which carries them as the server sends them.
The raw types are also named `RawInsertRecordsRequest`, `RawGetRecordsResponse`
and so on.

| Endpoints | Typed forms |
|-----------|-------------|
| `/insert/records`, `/update/records` | `InsertRecordsTyped[T](ctx, db, table, data, options)`, `InsertRecordsTypedWithRequest[T]` |
| `/get/records`, `/get/records/fromcollection`, `/get/records/byseries` | `GetRecordsTyped[T](...)`, decoded by the type the server names; `GetRecordsTypedWithType[T](ctx, db, recordType, ...)`, by a given type; `GetRecordsTypedWithRequest[T]` |
| `/execute/sql`, `/aggregate/groupby`, `/aggregate/unique`, `/aggregate/unpivot`, `/get/records/bycolumn` | Methods: `db.ExecuteSqlTyped(...)`, `db.ExecuteSqlTypedWithRequest(req)`, ...; the records as `[]*GenericRecord` with their `DataType` |

`T` is `*GenericRecord`, or a struct (or a pointer to one) whose fields are read
from the columns of their names, as described under
[Types and Records](#types-and-records): a column that no field matches fails
the call. The typed forms send binary encoding.

```go
salary := 5000.0
_, err := kinetica.InsertRecordsTyped(ctx, db, table, []Employee{
	{ID: 1, Name: "Ada", Salary: &salary, Hired: 1700000000000},
	{ID: 2, Name: "Brian", Hired: 1700000000000},
}, nil)
if err != nil {
	return err
}

// Decoded into the struct, by column name
employees, err := kinetica.GetRecordsTyped[Employee](ctx, db, table, 0, kinetica.EndOfSet, nil)
if err != nil {
	return err
}
for _, e := range employees.Data {
	fmt.Println(e.ID, e.Name)
}

// Or as GenericRecords of the type the server names
records, err := kinetica.GetRecordsTyped[*kinetica.GenericRecord](ctx, db, table, 0, 10, nil)
if err != nil {
	return err
}
fmt.Println(records.TotalNumberOfRecords, records.Data)

// SQL results are typed by the schema the response carries
result, err := db.ExecuteSqlTyped(ctx, "SELECT id, name FROM "+table, 0, kinetica.EndOfSet, "", nil, nil)
if err != nil {
	return err
}
fmt.Println(result.DataType.ColumnCount(), len(result.Data))
```

Records to insert are encoded by the type of the first: a struct by its own
type, its fields being the table's columns in order. To write a struct's fields
by column name, encode the records with `EncodeRecordsWithType` and send them
with `InsertRecords`, or use a `BulkInserter`. A record that does not encode is
sent empty, for the server to report.


## JSON Records

```go
answer, err := db.InsertRecordsFromJSON(ctx, `[{"id": 3, "name": "Cleo", "hired": 1700000000000}]`, table)
if err != nil {
	return err
}
fmt.Println(answer["status"]) // the server's answer, not checked by the client

records, err := db.GetRecordsJSON(ctx, table, []string{"id", "name"}, 0, 100)
if err != nil {
	return err
}
fmt.Println(records.TotalRecords(), records.JSONRecords())
```

- `InsertRecordsFromJSON` takes one JSON object or an array of them, and returns
  the server's whole answer without checking its status.
  `InsertRecordsFromJSONWithOptions` also takes `JSONOptions`, options to create
  the table with, and insertion options.
- `GetRecordsJSON` and `GetRecordsJSONWithOptions` (with an expression, an order
  and a having clause) read records as a JSON array. An answer nested deeper
  than 1000, or with a number of more than 1000 digits, a string of more than
  20,000,000 characters or a name of more than 50,000 bytes, fails with `Error
  reading JSON response`.
- `JSONOptions` and the response print their fields by their Go names
  (`JSONOptions{validateJSON=false, compressionOn=true}`).
- `IsValidJSON` and `IsValidJSONArray` check an object and an array leniently:
  `{a:1}` is a valid object, `[1,,2]` a valid array. A JSON `BulkInserter` that
  validates refuses what `IsValidJSON` finds invalid.
- `NewBulkInserterJSON` inserts JSON records in bulk; see below.


## BulkInserter

The `BulkInserter` inserts records in batches, each sent straight to the worker
rank that owns its records' shard. Background flush workers encode and send the
batches, retry them and fail over, and queue whatever fails for you to read;
`Flush` and `Close` also return the batches that failed. `Insert` only queues a
full batch, without waiting for it to be sent. So no insert call fails for a
batch: the next `Flush` or `Close` returns it, and `DrainErrors` holds it. The
counts lag until a batch is answered, and the job queue is unbounded unless
`InsertWithBackpressure` takes in-flight permits.

```go
options := kinetica.NewBulkInserterOptions().
	SetUpdateOnExistingPK(true).
	SetReturnIndividualErrors(true).
	SetAllowPartialBatch(true)

inserter, err := kinetica.NewBulkInserterContext(ctx, db, table, 10000, 0, options)
if err != nil {
	return err
}

for i := int32(0); i < 100000; i++ {
	if err := inserter.Insert(Employee{ID: i, Name: fmt.Sprintf("e%d", i)}); err != nil {
		return err // a record that cannot be routed, or the inserter is closed
	}
}

err = inserter.Close()
var failed *kinetica.InsertErrors
switch {
case errors.As(err, &failed): // the batches that failed since the previous flush
	log.Printf("%d batch(es) failed, %d record(s): %s", len(failed.Errors), len(failed.Records), failed.Message)
case err != nil:
	return err
}
for _, e := range inserter.DrainErrors() { // every failure, record errors included
	log.Printf("%d record(s) failed at %s: %s", e.RecordCount, e.WorkerURL, e.Message)
}
fmt.Println(inserter.GetCountInserted(), inserter.GetCountUpdated())
```

**Constructors.**

| Constructor | Notes |
|-------------|-------|
| `NewBulkInserterContext(ctx, db, table, batchSize, numWorkers, options)` | `ctx` bounds the requests construction sends |
| `NewBulkInserterWithOptions(db, table, batchSize, numWorkers, options)` | The same, with `context.Background()` |
| `NewBulkInserterJSON(ctx, db, table, batchSize, numWorkers, options, jsonOptions)` | JSON records |
| `NewBulkInserter(db, table, batchSize, workers, flushInterval, insertOptions)` | Deprecated |

`numWorkers` is the number of flush workers, that is, of batches sent at once; 0
starts one per CPU. `nil` options means `NewBulkInserterOptions()`. Construction
fails if the user lacks insert permission on the table, or update permission
with `update_on_existing_pk` (`User <name> doesn't have requisite permissions on
the table <t> to use BulkInserter`), if the batch size is below 1, or if the
table does not exist.

**Records.** `Insert` takes a `map[string]any` (values by column name), a
`*GenericRecord`, or a struct or a pointer to one, described as for
`NewTypeFromStruct`. Maps and structs are written in the columns of the record
type: the table's type, or the one `SetRecordType` gives. A column a map lacks
is written as null, which fails the record for a column that is not nullable. A
struct's fields are written by column name, as `EncodeRecordsWithType` writes
them: in any order, each number converted to its column's type, a value that
does not fit failing its record, and a struct with no field for a column
refused when it is inserted. A record type that leaves out columns with defaults
has the server fill them in. A map's `bool` goes only into a `boolean` column, as for a
`GenericRecord`. A `*GenericRecord` is written by its own type. A record whose
type implements `ShardKeyExtractor` gives its own shard key values. A JSON
inserter takes JSON objects as `string`, `[]byte` or `json.RawMessage`.

**Insert methods.**

| Method | Notes |
|--------|-------|
| `Insert(record)` | Routes and buffers the record; a full batch goes to the flush workers |
| `InsertBatch(records []any)`, `InsertBatchOf[T](bi, records []T)` | Routes a list in parallel from 500 records, locks each destination once, and sends a batch each time one fills |
| `InsertWithBackpressure(ctx, record)` | As `Insert`, but waits for an in-flight permit when the record fills a batch |
| `InsertWithShardKey(record, values)` | Routed by the given `ShardKeyValues` |
| `InsertStruct(record, routingMap)` | Routed by the values of `routingMap` |

An insert method fails only for its own records: one it cannot route, or, after
`Close`, one that fills a batch. `InsertBatch` stops at the first record it
cannot route, the records before it queued, and returns an `*InsertErrors` whose
`Records` are the records not queued. A JSON inserter that validates refuses a
list holding an invalid record with an `*InsertErrors` too, with nothing queued.

**Flushing and closing.** Records leave the client when a batch fills, when the
timed flush runs, or when you flush.

| Method | Waits | Notes |
|--------|-------|-------|
| `Flush()` | Yes | Sends every buffered record and waits for the batches handed over before the call. A table read afterwards sees them |
| `FlushContext(ctx)` | Until `ctx` ends | As `Flush` |
| `FlushNoWait()` | No | Hands the batches over and returns |
| `Close()` | Yes | Stops the timed flush, flushes, waits for every batch, stops the workers and logs a summary |
| `CloseWithTimeout(d)`, `CloseContext(ctx)` | Bounded | As `Close`; when time runs out, fails and leaves the workers running so the batches can still finish |

`Flush`, `FlushContext`, `Close`, `CloseContext` and `CloseWithTimeout` return
an `*InsertErrors` when batches failed since the previous flush, whether the
insert methods, the timed flush or the call itself handed them over. Its
`Message` and `URL` are the first failure's message and head node URL, and its
`Records` the records of every failure, which `Errors` lists; `Error()` adds
`(and <n> more failure(s))` when there are several. Records the server refused
one by one (`return_individual_errors`) are not among them: a nil error means no
batch failed, not that every record went in. Read the error queue too:

- `DrainErrors()` returns and empties the queued `InsertError`s: every failed
  batch, and every record the server refused. Each has the head node `URL` (or
  `""` where there is none), the rank's `WorkerURL`, the `Records` that failed
  and their `RecordCount`, the `Message` and the `Cause`. `GetErrorCount()` and
  `GetFailedRecordCount()` count them.
- `DrainWarnings()` returns and empties the queued `InsertWarning`s: the
  warnings the server reported, and the records a re-sent batch may already
  have stored. Each has the head node `URL` of the cluster its batch was sent
  to (or `""` where there is none), the `Message`, and, for records that may
  already have been stored, the `Records`. `GetWarningCount()` counts them.
- `GetDLQ()` is deprecated: its channel drops failures when 100 are unread.

**Ordering.** On a table with a primary key, a batch is not sent until the
batches cut before it that hold one of its keys are done, whichever rank they go
to, so a key's upserts apply in the order they were inserted, whichever
goroutines insert them; batches that share no key are sent at once. To keep
that order, goroutines inserting at once share one buffer per rank, and wait on
one another more than they do on a table without a primary key. A table without
a primary key has no order kept. A JSON inserter reads no keys: in head-node
mode, or with a single worker rank, its batches are sent one at a time in the
order they were cut, which keeps a key's upserts in order; with several worker
ranks it keeps no order.
`SetParallelSendsPerRank(true)` turns the order off.

**Options.**

| Setter | Default | Notes |
|--------|---------|-------|
| `SetUpdateOnExistingPK`, `SetIgnoreExistingPK`, `SetAllowPartialBatch`, `SetTruncateStrings`, `SetReturnIndividualErrors`, `SetOption(key, value)` | none | `/insert/records` options sent with every batch |
| `SetMaxRetries` | 7 | A batch's budget of re-sends to the same server, in place of the connection's; a batch into a table with a primary key is re-sent after a lost response too. Then it fails over |
| `SetMaxInFlightBatches` | 100 | Permits; bounds `InsertWithBackpressure` |
| `SetFlushOptions` | no timed flush | `NewFlushOptions(flushWhenFull, intervalSeconds)`; held, not copied |
| `SetWorkerList` | `nil` | `nil` uses the connection's worker ranks; `NewWorkerListEmpty()` sends everything to the head node |
| `SetBatchListener` | none | Told of every batch once it succeeds or finally fails |
| `SetRecordType` | the table's type | The type of the records: sent as `request_schema_str`, and the columns maps and structs are written in |
| `SetParallelSendsPerRank` | `false` | See Ordering above |

`GetKinetica()` returns the connection the inserter sends through.

**Backpressure.** `Insert` and `InsertBatch` take a permit when one is free and
send the batch either way, so they never wait. `InsertWithBackpressure` waits
for a permit, so with it alone at most `MaxInFlightBatches` batches are in
flight. If its context ends while it waits, the batch is sent without a permit
and the context's error returned. `GetBackpressureMetrics()` reports the
permits and pending batches.

**Timed flush.** `NewFlushOptions(false, 5)` sends every buffered record every 5
seconds. With `NewFlushOptions(true, n)`, a run sends only batches that are
already full, and since the insert methods send a batch the moment it fills, it
usually finds nothing to send. `SetTimedFlushOptions` replaces the options and
restarts the timer, and `StopTimedFlush` stops it. A change made through the
setters of the `*FlushOptions` given takes effect: `FlushWhenFull` at the next
run, `FlushInterval` when the timer is next set. The batches a run hands over
that fail are returned by the next `Flush` or `Close`.

**JSON mode.**

```go
inserter, err := kinetica.NewBulkInserterJSON(ctx, db, table, 10000, 0, nil,
	kinetica.NewJSONOptions(true, false)) // check each record is a JSON object
if err != nil {
	return err
}
if err := inserter.Insert(`{"id": 4, "name": "Dmitri", "hired": 1700000000000}`); err != nil {
	return err
}
return inserter.Close()
```

Each JSON record goes to the rank of a random shard, and a batch is sent as one
JSON array to the rank's `/insert/records/json`, uncompressed.

Share a `BulkInserter` by its pointer; it is safe for concurrent use. Close it
when done: one that nothing holds any more is stopped by a finalizer, which
discards what it buffered, with a warning.


## RecordRetriever

A `RecordRetriever` looks records up by key on the worker rank that holds them,
and fails over and refreshes its shard mapping as needed. A lookup the server
answers while its shards are being rebalanced still returns its records if the
refresh that follows fails; a warning is logged, and the next lookup refreshes
first.

```go
tableType, err := kinetica.NewTypeFromTable(ctx, db, table)
if err != nil {
	return err
}
retriever, err := kinetica.NewRecordRetriever(ctx, db, table, tableType)
if err != nil {
	return err
}
resp, err := retriever.GetByKey(ctx, []kinetica.ShardKeyValue{kinetica.NewShardKeyInt(1)}, "")
if err != nil {
	return err
}
for _, record := range resp.Data {
	fmt.Println(record)
}

typed, err := kinetica.NewTypedRecordRetriever[Employee](ctx, db, table, tableType, nil, nil)
if err != nil {
	return err
}
employees, err := typed.GetByKey(ctx, []kinetica.ShardKeyValue{kinetica.NewShardKeyInt(1)}, "name <> ''")
```

- The key values are one per key column, in key order: the table's shard key,
  or its primary key when it has none (`GetShardColumnNames`). Each must be of
  its column's type: `NewShardKeyInt`, `NewShardKeyLong`, `NewShardKeyString`,
  `NewShardKeyDate`, ..., and `NewShardKeyNull` for a null.
- With an expression and no key values, `GetByKey` reads the matching records
  through the head node (a live worker, for a replicated table); with neither,
  the whole table.
- `GetColumnsByKey` reads chosen columns. `GetByKeyWithOffset` and
  `GetColumnsByKeyWithOffset` start at an offset, which a lookup retried after
  a failover or a shard mapping update keeps.
- On a replicated table, a lookup's whole filter (its key and expression)
  chooses the live worker it is read from: every page of one lookup comes from
  one worker, whatever other lookups are made between its pages and from
  whichever goroutine, while different filters, and different retrievers with
  one filter, are spread over the workers. A filter moves to another worker
  only when the set of live workers changes; pages read on either side of such
  a change may repeat or skip records.
- A retrieval whose options ask the server to sort the records (`sort_by`, or
  `order_by` for columns) is read through the head node whatever the table,
  since a worker rank does not sort. A lookup already reading from a worker
  stays there: a sort set during it is refused by that worker, and the lookup
  fails, rather than its remaining pages coming from the head node in another
  order.
- `RecordRetriever` returns `*GenericRecord`s. `TypedRecordRetriever[T]`
  decodes into a struct.
- `NewRecordRetrieverWithWorkers`, `NewRecordRetrieverWithOptions` and
  `NewRecordRetrieverWithRetrieverOptions` take a worker list and retrieval
  options. Worker lists are compared resolving host names, so a list naming the
  cluster's ranks by other host names (`localhost` for `127.0.0.1`) is kept when
  the retriever refreshes its routing, as the `BulkInserter` keeps one too.
- Failures read: `Unable to calculate the shard value; please check data for
  unshardable values: ...` for a key that cannot be routed, and the messages of
  a failure and of its retry joined by `; the retry after recovery also failed:
  `.


## SQL

See [SQL_API.md](SQL_API.md) for the whole SQL API.

### Execute and Query

`Execute` runs a statement and returns the number of records it affected;
`Query` runs a query and returns its records:

```go
affected, err := db.Execute(ctx, "DELETE FROM "+table+" WHERE id > 100")
if err != nil {
	return err
}
fmt.Println(affected, "deleted")

records, err := db.Query(ctx, "SELECT id, name FROM "+table+" ORDER BY id")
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

affected, err = db.ExecuteWithParameters(ctx, "UPDATE "+table+" SET name = ? WHERE id = ?",
	kinetica.SQLParametersValues("Ada L.", "1"), nil)
```

- `Execute` and `ExecuteWithParameters` return the number of records affected.
- `Query` and `QueryWithParameters` return an `SQLIterator`, which reads the
  results `DefaultSQLIteratorBatchSize` (10000) records at a time from a paging
  table of its own. Iterate with `All`, or with `HasNext` and `Next`. `Close`
  drops the tables the query made. `NewSQLIterator` takes a batch size and
  options.
- `SQLParametersValues(...)` sends values as a JSON array of strings,
  `SQLParametersJSON(...)` typed values (`[1,2.5,null,"a"]`, slices for several
  rows), and `SQLParametersText(text)` sends text as it is, as the statement's
  `query_parameters`.

### SQLClient

`SQLClient` runs statements over `/execute/sql` and parses the results, with
helpers to page through large ones.

```go
client, err := kinetica.NewSQLClient(db)
if err != nil {
	return err
}
result, err := client.Execute(ctx, "SELECT COUNT(*) FROM "+table)
if err != nil {
	return err
}
count, err := kinetica.SQLResultScalar[int64](result)
if err != nil {
	return err
}
fmt.Println(count)

all, err := client.ExecuteAll(ctx, "SELECT id, name FROM "+table+" ORDER BY id", 1000)
if err != nil {
	return err
}
var rows []struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
}
if err := all.Decode(&rows); err != nil {
	return err
}
fmt.Println(len(rows))
return client.ClearResultTables(ctx, all) // any paging table the pages were read through
```

- `SQLResult` reads a JSON-encoded response: `RowCount`, `ColumnNames`,
  `Rows`, `Column`, `Get`, `Scalar` and `Decode`.
- `ExecuteAll` reads every page of a result into one; `ExecutePaginated` hands
  them to a callback a page at a time.
- A query can leave a paging table on the server (`PagingTable`), which is
  yours to clear: `ClearResultTables` clears a result's.
- `SQLHints` writes Kinetica's SQL hints into a statement or its options.

### BatchingSQLClient

`BatchingSQLClient` takes plain SQL, but batches `INSERT INTO ... VALUES`
statements through the `BulkInserter`, for bulk loading.

```go
hints := kinetica.NewSQLHints().SetUpdateOnExistingPK(true) // upsert
client, err := kinetica.NewBatchingSQLClient(db, 10000, 0, kinetica.WithBatchingHints(hints))
if err != nil {
	return err
}
for i := 0; i < 100000; i++ {
	sql := fmt.Sprintf("INSERT INTO %s (id, name, hired) VALUES (%d, 'e%d', 0)", table, i, i)
	if _, err := client.Execute(ctx, sql); err != nil {
		return err
	}
}

// Any other statement flushes what is buffered first, so it sees every record
result, err := client.Execute(ctx, "SELECT COUNT(*) FROM "+table)
if err != nil {
	return err
}
count, err := kinetica.SQLResultScalar[int64](result)
if err != nil {
	return err
}
fmt.Println(count)

stats, err := client.Close(ctx)
var flushErr *kinetica.BatchingFlushError
if errors.As(err, &flushErr) {
	log.Printf("%d records of %s refused: %v", flushErr.FailedRecordCount, flushErr.Table, flushErr)
}
fmt.Println(stats.RecordsInserted, stats.RecordsUpdated, stats.RecordsPerSecond)
```

- `NewBatchingSQLClient(db, batchSize, numWorkers, options...)` takes the batch
  size (at least 1) and the flush workers of each `BulkInserter` (one per CPU
  below 1). `WithBatchingInserterOptions` gives the `BulkInserter` options, and
  `WithBatchingHints` the SQL hints; the hints' `update_on_existing_pk` and
  `ignore_existing_pk`, when set, replace those of the `BulkInserter` options.
- **What is batched.** An `INSERT INTO table (columns) VALUES (...), ...`
  statement (`INSERT INTO` with one space, any case) has its rows read into
  `GenericRecord`s of the table's type, buffered per table, and `Execute`
  returns a nil result. A quoted identifier matches its column exactly, an
  unquoted one in any case, and `"my_schema"."t"` and `my_schema.t` name the
  same table. When a table has the batch size of records buffered, they are
  flushed through the table's `BulkInserter`, made at its first flush and kept
  until `Close`, `SetHints` or a failed flush.
- **What runs directly.** An INSERT with no column list, an `INSERT ... SELECT`,
  an INSERT that carries an inline hint (a comment holding `KI_HINT`), an INSERT
  with a comment before it or among its rows, and every other statement run as
  they are, with the hints' options, after every pending buffer has been
  flushed. `Execute` returns their result.
- `Flush(ctx)` flushes every table, in the order first named, and `Close(ctx)`
  flushes and closes the client, returning its `BatchingStats`; after it,
  `Execute` and `Flush` fail. `Stats()` returns the statistics so far: the
  INSERTs buffered, the records inserted and updated, the flushes, the time
  since the first statement and the records per second. `PendingCount()` is the
  records buffered.
- **Failures.** An INSERT that cannot be read, or whose values do not fit their
  columns, fails with an `SQLError`, and none of its rows is buffered. A flush
  that does not insert every record fails with an `SQLError` whose cause is a
  `*BatchingFlushError`: the table, the records the `BulkInserter` was not
  given, the `InsertError`s it queued, and the number of records refused.
  `Flush` and `Close` try every table, and return the failures joined.
- The context bounds the requests a statement and its flushes send, but not the
  wait for a flush's batches to land. A `BatchingSQLClient` is safe for
  concurrent use; its methods run one at a time.

### The Released Helpers

The SQL helpers released before these remain: `ExecuteSqlRaw`,
`ExecuteSqlMap` and `ExecuteSqlStruct` with their `WithOpts` forms,
`ExecuteSQLStructs[T]`, `ShowTableDDL`, `ShowStoredProcedureDDL` and the
`ShowExplainVerbose` helpers.


## KiFS

The `kifs` package uploads files to the Kinetica File System and downloads them,
and ingests local files into a table.

```go
handler := kifs.NewFileHandler(db)

if err := handler.CreateDirectory(ctx, "my_dir", true); err != nil {
	return err
}
if _, err := handler.Upload(ctx, "/data/*.csv", "my_dir"); err != nil {
	return err // the failures, a line each; the results say which
}
if _, err := handler.Download(ctx, "my_dir/a.csv", "/tmp/out"); err != nil {
	return err
}

ingestOptions := kifs.NewDefaultIngestOptions().
	SetFileType(kifs.FileTypeDelimitedText).
	SetTextHasHeader(true)
result, err := handler.Ingest(ctx, []string{"/data/*.csv"}, "my_table", ingestOptions, nil)
if err != nil {
	return err
}
fmt.Println(result.CountInserted, "inserted")
```

- **Uploads** take local file names, directory names or glob patterns (`*`,
  `**`, `?`, `[...]`, `{a,b}`). A file given by name is uploaded alone; a
  directory given by name uploads its files, as `<directory>/*` does. With
  `UploadOptions.Recursive` (the default), a pattern or a directory also takes
  the files in its subdirectories, each uploaded to its path below the directory
  searched. Files larger than `FileSizeToSplit` (60 MB by default) go up in
  parts, the others in batches of up to that size, `ThreadPoolSize` (5) batches
  at a time. An invalid pattern fails, caused by a `*kifs.GlobSyntaxError`.
- **Local names** are resolved before anything is uploaded, for `Ingest` as for
  the uploads. A name that exists is taken as it is written: `q[1].csv` is the
  file of that name when there is one, and a pattern only when there is not. On
  Windows a backslash separates path components; elsewhere it escapes the next
  character of a pattern. The call fails, and nothing is uploaded, if a name
  cannot be resolved (a file that does not exist, a pattern that matches no
  file, a directory holding none, a directory that cannot be read): one error
  names every such name of the call, a line each. It also fails if two
  different local files would be uploaded to the same KiFS path, as `/a/x.csv`
  and `/b/x.csv` sent to one directory would be. The same file named twice is
  uploaded once.

  ```text
  Configuration error: Local files could not be resolved; nothing was uploaded:
    /data/*.json: no local file matches the pattern
    /data/empty: the directory holds no file to upload
    /data/locked/*.csv: open /data/locked: permission denied
  ```
- **Downloads** keep each file's path below the KiFS path asked for: downloading
  `dir` saves `dir/a.csv` as `<local>/a.csv` and `dir/sub/x.csv` as
  `<local>/sub/x.csv`. A file whose local path another file of the download has
  fails rather than overwrite it, and a file named twice is downloaded once.
  Each file is written to a temporary file beside the local one and renamed into
  place, so a failed download leaves the local copy as it was. The default
  options overwrite an existing file; `NewDownloadOptions()` does not: a file
  that exists locally is then not fetched, and has no `Result`.
- A transfer goes on past a failure: it returns a `Result` per file or batch,
  and the failures together as one error.
- **Ingest** uploads the files to a staging place of their own, `~/<uuid>` in
  the user's KiFS home directory, inserts them with
  `/insert/records/fromfiles`, and then deletes the files it staged, with one
  `/delete/files` request for `~/<uuid>/*`. Each file is inserted once, however
  many names matched it. A file given by name stages and inserts only that file;
  a pattern, or a directory given by name, every file it found, those in
  subdirectories included. `IngestFromKifs` inserts files already in KiFS.
- `UploadWithOptions`, `DownloadWithOptions` and the others take options and a
  progress listener (`UploadListenerFuncs`, `DownloadListenerFuncs`).
- **Options stay live**: a `FileHandler` keeps the `FileHandlerOptions` it is
  given, and `GetOptions` returns them, so a change applies to the transfers
  started afterwards. The setters take any value; each transfer checks the
  values when it starts, failing if one is invalid.
- Directory and file management: `ShowFiles`, `ShowDirectories`,
  `DeleteFiles`, `DeleteDirectory`, `KifsFileExists`, `KifsDirectoryExists`.
  The existence checks, and so an upload's check of its directory, take the
  user's home directory as `~` and a path under it as `~/...`.


## Logging

The client logs with [zap](https://pkg.go.dev/go.uber.org/zap), and needs no
set-up to do so: with no configuration file, it logs to the console (standard
output) at `INFO`, one line per entry with its time, its level, the file and
line of the client code that logged it, and its message
(`2026-01-02 15:04:05.000	INFO	kinetica/ha.go:391	Failed back to ...`). A YAML
configuration file, when a client finds one as it is created, takes over. Every
client in the process shares the one logger.

- The file is the one `LogConfigFile` names, and failing that
  `./kinetica/log_config.yaml`, relative to the working directory, which
  `NewKineticaOptions` also sets. The package does not embed it, so a program
  run from anywhere but this repository's root names its own or logs to the
  console.
- When no file can be read, the client logs to the console at `INFO`, or at
  the level `SetLogLevel` has set. A file a later client names still takes
  over, for every client from then on.
- The file is a zap configuration, of which `level`, `disableCaller`,
  `encoderConfig` and `outputPaths` are used. Each entry carries the file and
  line of the client code that logged it, under the encoder configuration's
  `callerKey` and in its `callerEncoder`'s form (`short` if it names none),
  unless `disableCaller` is true or there is no `callerKey`. An output path of `stdout` writes to the console. An
  output path of `lumberjack://localhost/<file>?maxSize=10&maxBackups=5&maxAge=10`
  writes JSON to a file rotated by size with
  [lumberjack](https://pkg.go.dev/gopkg.in/natefinch/lumberjack.v2); the defaults
  are 10 MB, 5 backups and 10 days. Time-based rotation is not supported. Other
  output paths, and `errorOutputPaths`, are ignored.
- `db.Logger()` returns the client's `*zap.Logger`, never nil, for code that
  should log as the client does.
- `kinetica.SetLogLevel("DEBUG")` changes the shared logger's level at run time,
  the console logger's as a configuration file's:
  `TRACE`, `DEBUG`, `INFO`, `WARN`, `ERROR` or `OFF`, in any case.
  `kinetica.LogLevel()` returns the level as a `zap.AtomicLevel`, which can
  also be served over HTTP.
- `TRACE` is a level of its own below `DEBUG`. zap names no such level: it is
  `zap.DebugLevel - 1`, written `TRACE` in the log. `SetLogLevel("TRACE")`
  turns it on; a configuration file's `level` cannot name it. A logger given
  with `SetLogger` logs the trace lines when its own level is
  `zap.DebugLevel - 1` or lower.
- `KineticaOptions.SetLogger(logger)` gives a connection a `*zap.Logger` of its
  own, in place of the shared one; its fail-back poller, `BulkInserter`s,
  `RecordRetriever`s and KiFS handlers log to it too. Its level is yours to set.

At `error`, the client logs each request that gets no response (`Returning a
server exit after <N>ms due to :: root cause : [ ... ]`). At `warn`, failovers
(`Got a server exit when trying endpoint ...`, `Got an HTTP error when trying
endpoint ...`), batch retries and failed batches. At `info`, the fail-backs that
succeed and a `RecordRetriever` falling back to the head node; connecting, the
`BulkInserter` and a successful KiFS transfer log nothing at `info`. At `debug`,
it logs discovery, the connection and its options (the passwords masked),
routing, HTTP retries, each `BulkInserter`'s creation, close and failovers,
every batch, and each KiFS transfer. At `trace`, it also logs each request it
sends (`Submitting request to ...`, `Sending request to ...`), each JSON
response (`<Status|Message|Type|Response>: ...`) and each page of SQL results
an iterator reads (`Retrieved <n/total> records ...`).

The repository's `kinetica/log_config.yaml`, less the fields the client
ignores:

```yaml
level: 'info'
disableCaller: false
encoding: 'console'
encoderConfig:
  messageKey: 'msg'
  levelKey: 'level'
  timeKey: 'ts'
  nameKey: 'logger'
  callerKey: 'caller'
  functionKey: 'function'
  stacktraceKey: 'stacktrace'
  skipLineEnding: false
  lineEnding: "\n"
  levelEncoder: 'capital'
  timeEncoder: 'iso8601'
  durationEncoder: 'string'
  callerEncoder: 'full'
  nameEncoder: 'full'
  consoleSeparator: ' | '
outputPaths:
  - 'stdout'
  - 'lumberjack://localhost/logs/gpudb-api.log?maxSize=10&maxBackups=5&maxAge=10'
```


## Running the Tests

The unit tests need no server:

```bash
go test ./kinetica/...
go test -race ./kinetica/...
```

They include fake-server tests of the transport, failover, fail-back, the
`BulkInserter` and KiFS, and a check that the generated code is up to date with
the committed schemas. Some fake servers listen on addresses such as
`127.0.0.2`, which Linux routes to the loopback interface.


## Further Reading

- [The package documentation](https://pkg.go.dev/github.com/kineticadb/kinetica-api-go/v7/kinetica):
  every type and function of the API.
- [SQL_API.md](SQL_API.md): the SQL API.
- [example/README.md](example/README.md): the examples.


## Support

For bugs, please submit an
[issue on Github](https://github.com/kineticadb/kinetica-api-go/issues).

For support, you can post on
[stackoverflow](https://stackoverflow.com/questions/tagged/kinetica) under the
``kinetica`` tag or
[Slack](https://join.slack.com/t/kinetica-community/shared_invite/zt-1bt9x3mvr-uMKrXlSDXfy3oU~sKi84qg).

## Contact Us

- Ask a question on Slack:
  [Slack](https://join.slack.com/t/kinetica-community/shared_invite/zt-1bt9x3mvr-uMKrXlSDXfy3oU~sKi84qg)
- Follow on GitHub:
  [Follow @kineticadb](https://github.com/kineticadb)
- Email us:  <support@kinetica.com>
- Visit:  <https://www.kinetica.com/contact/>
