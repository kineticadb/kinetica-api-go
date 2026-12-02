package kinetica

// The record retriever: lookups of a table's records by key, sent to the
// worker rank that holds them.
//
// A retriever is given the Type of the table's records. It takes key values
// as ShardKeyValue (with NewShardKeyNull for a null), and returns the
// records decoded: as *GenericRecord (RecordRetriever), or as a struct T
// (TypedRecordRetriever[T]).
//
//	recordType, err := kinetica.NewTypeFromTable(ctx, db, "my_table")
//	retriever, err := kinetica.NewRecordRetriever(ctx, db, "my_table", recordType)
//
//	// The records of key 123, from the rank that holds them
//	response, err := retriever.GetByKey(ctx, []kinetica.ShardKeyValue{kinetica.NewShardKeyInt(123)}, "")
//
//	// Every record matching a filter, through the head node
//	response, err = retriever.GetByKey(ctx, nil, "status = 'active'")

import (
	"context"
	"fmt"
	"hash/maphash"
	"maps"
	"math/rand/v2"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// RecordRetrieverOptionKeys contains constants for RecordRetriever options.
var RecordRetrieverOptionKeys = struct {
	// Expression specifies a filter expression for retrieving records
	Expression string
	// FastIndexLookup enables fast index lookup when retrieving by key
	FastIndexLookup string
	// True is the value constant for boolean true in options
	True string
	// False is the value constant for boolean false in options
	False string
}{
	Expression:      "expression",
	FastIndexLookup: "fast_index_lookup",
	True:            "true",
	False:           "false",
}

// EndOfSet is the limit that asks for every record, up to the server's own
// limit, which a retriever sends with every retrieval.
const EndOfSet int64 = -9999

// RecordRetrieverOptions holds the options a retriever passes to its
// /get/records and /get/records/bycolumn calls.
type RecordRetrieverOptions struct {
	// Options are passed to every retrieval. A retrieval's expression and
	// fast index lookup are set by the retriever.
	Options map[string]string
}

// NewRecordRetrieverOptions creates a new RecordRetrieverOptions with default values.
func NewRecordRetrieverOptions() *RecordRetrieverOptions {
	return &RecordRetrieverOptions{
		Options: make(map[string]string),
	}
}

// SetOption adds a custom option to the options map.
func (o *RecordRetrieverOptions) SetOption(key, value string) *RecordRetrieverOptions {
	if o.Options == nil {
		o.Options = make(map[string]string)
	}
	o.Options[key] = value
	return o
}

// SetExpression sets the expression filter for retrieving records.
func (o *RecordRetrieverOptions) SetExpression(expression string) *RecordRetrieverOptions {
	return o.SetOption(RecordRetrieverOptionKeys.Expression, expression)
}

// SetFastIndexLookup enables/disables fast index lookup.
func (o *RecordRetrieverOptions) SetFastIndexLookup(enabled bool) *RecordRetrieverOptions {
	if enabled {
		return o.SetOption(RecordRetrieverOptionKeys.FastIndexLookup, RecordRetrieverOptionKeys.True)
	}
	return o.SetOption(RecordRetrieverOptionKeys.FastIndexLookup, RecordRetrieverOptionKeys.False)
}

// GetOptions returns a copy of the options map.
func (o *RecordRetrieverOptions) GetOptions() map[string]string {
	if o.Options == nil {
		return make(map[string]string)
	}
	return maps.Clone(o.Options)
}

// retrieverRouting is an immutable snapshot of where lookups go: whether
// multi-head lookups are usable, the worker rank URLs, which of them are
// live, and the shard mapping. A rebuild publishes a new one with a single
// store, so a lookup routes by all of the old state or all of the new, never
// by a mixture.
//
// Unlike the BulkInserter's, it has no head-node flag: a retriever reads a
// replicated table from any live worker, since each holds the whole table,
// so "not using multi-head" is exactly !multiHead.
type retrieverRouting struct {
	// multiHead is whether multi-head lookups are usable.
	multiHead bool
	// workerURLs are the worker ranks' base URLs: entry i is rank i+1, and a
	// rank removed from the cluster keeps its slot as nil, so the indices
	// stay aligned with the rank numbers the shard mapping refers to.
	workerURLs []*url.URL
	// liveWorkerIndices are the indices of workerURLs holding a live worker,
	// derived from workerURLs, never supplied.
	liveWorkerIndices []int
	// routingTable is the shard-to-rank mapping, nil when not known.
	routingTable []int32
}

// newRetrieverRouting returns a routing state, deriving its live worker
// indices from its URLs.
func newRetrieverRouting(multiHead bool, workerURLs []*url.URL, routingTable []int32) *retrieverRouting {
	live := []int{}
	for i, u := range workerURLs {
		if u != nil {
			live = append(live, i)
		}
	}
	return &retrieverRouting{multiHead: multiHead, workerURLs: workerURLs, liveWorkerIndices: live,
		routingTable: routingTable}
}

// withRoutingTable returns a copy carrying a different shard mapping. The
// URLs are unchanged, and so are the live worker indices derived from them.
func (r *retrieverRouting) withRoutingTable(routingTable []int32) *retrieverRouting {
	return &retrieverRouting{multiHead: r.multiHead, workerURLs: r.workerURLs, liveWorkerIndices: r.liveWorkerIndices,
		routingTable: routingTable}
}

// isRetrievalConnectionFailure reports whether err is a connection failure:
// the server could not be reached, including the connection failure the
// client reports once its own failover has run out. A server exit and an
// HTTP (submit) failure do not count.
func isRetrievalConnectionFailure(err error) bool {
	return KindOf(err) == KindConnection
}

// isRetrievalFailoverTrigger reports whether a failed lookup should fail
// over to another cluster: a server exit or a connection failure. Unlike a
// request the connection fails over itself, an HTTP (submit) failure does
// not. Only the outermost error counts.
func isRetrievalFailoverTrigger(err error) bool {
	kind := KindOf(err)
	return kind == KindExit || kind == KindConnection
}

// retrieverCore is the state and the logic a RecordRetriever and a
// TypedRecordRetriever share.
type retrieverCore struct {
	kinetica        *Kinetica
	tableName       string
	recordType      *Type
	tableReplicated bool
	shardKeyBuilder *RecordKeyBuilder

	// rankSeed is mixed into the choice of worker rank for a lookup on a
	// replicated table, so that one filter goes to one rank for this
	// retriever, but not to the same rank for every retriever: a lookup many
	// clients make is spread over the ranks by client. Set once, at
	// construction; see liveWorkerURLFor.
	rankSeed maphash.Seed

	optionsMu sync.RWMutex
	options   map[string]string

	// routing is where lookups go. A lookup loads it once and routes by
	// that one snapshot throughout.
	routing atomic.Pointer[retrieverRouting]

	shardVersion    atomic.Int64
	shardUpdateTime atomic.Int64

	// monitor is the retriever's lock: forceFailover, updateShardMapping and
	// rebuildWorkerURLsLocked hold it, so a failover and a rebuild never run
	// alongside another. It is held across network calls, so it is taken
	// with acquireLock, which gives up when the caller's context ends. It
	// guards the fields below it.
	monitor chan struct{}
	// workerList is the list the worker URLs were built from.
	workerList *WorkerList
	// lastSnapshot is the connection's multi-head snapshot the worker URLs
	// were last built from, compared by identity to tell whether the
	// connection has moved or re-probed since.
	lastSnapshot *multiHeadState
	// pendingRoutingTable is the shard mapping most recently fetched, which
	// may not have been published yet. nil is none; a fetched mapping is
	// never nil, even when empty.
	pendingRoutingTable []int32
	// rebuildOwed is set by an update that found the connection moving
	// under it, and so published nothing, or that failed after the server
	// reported rerouted data, and cleared by the next one to publish: until
	// then each lookup rebuilds first. Written under the monitor, except by
	// a lookup whose update after rerouted data failed, which sets it just
	// after: an update clearing it in between fetched its mapping after that
	// failure, so losing the set loses nothing, and a set landing after the
	// clear costs one more update.
	rebuildOwed atomic.Bool

	// haMu guards cluster, where this retriever last saw the connection:
	// its head node URL and the count of the connection's switches, with
	// the connection's moves, under a lock of their own.
	haMu    sync.Mutex
	cluster clusterPosition
}

// TypedRecordRetriever retrieves the records of one table, decoded as values
// of T, with support for multi-head key lookups. T is *GenericRecord (see
// RecordRetriever), or a struct, or a pointer to one, whose fields are read
// from the columns of their names, as NewTypeFromStruct describes them.
//
// A lookup by key goes to the worker rank that holds the key's records,
// when the cluster gives this client multi-head access: the rank the key's
// shard maps to for a sharded table, or any live rank for a replicated one.
// Otherwise, and for a retrieval without keys, it goes through the head
// node. After a failure the retriever fails over to another cluster when
// the failure calls for it, refreshes its shard mapping and worker URLs,
// and retries when either changed. A lookup the server reports having
// rerouted, as it does while shards are being rebalanced, refreshes them too;
// should that refresh fail, the records read are still returned, the failure
// is logged, and the next lookup refreshes before it is routed.
//
// A TypedRecordRetriever is safe for concurrent use.
type TypedRecordRetriever[T any] struct {
	retrieverCore
}

// RecordRetriever retrieves the records of one table as *GenericRecord, with
// support for multi-head key lookups. See TypedRecordRetriever.
type RecordRetriever = TypedRecordRetriever[*GenericRecord]

// NewRecordRetriever creates a retriever of the records of tableName, which
// are of recordType, returning them as *GenericRecord. Its worker list is
// the connection's own worker addresses, and it retrieves with no options.
//
// The table need not exist yet. Construction fails when recordType has a
// key column of a type that cannot be a key, and when the first fetch of the
// shard mapping fails other than by a connection failure.
func NewRecordRetriever(ctx context.Context, db *Kinetica, tableName string, recordType *Type) (*RecordRetriever, error) {
	return newTypedRecordRetriever[*GenericRecord](ctx, db, tableName, recordType, nil, nil)
}

// NewRecordRetrieverWithRetrieverOptions creates a retriever, as
// NewRecordRetriever does, passing options to its retrievals.
func NewRecordRetrieverWithRetrieverOptions(ctx context.Context, db *Kinetica, tableName string, recordType *Type,
	options *RecordRetrieverOptions) (*RecordRetriever, error) {
	var opts map[string]string
	if options != nil {
		opts = options.GetOptions()
	}
	return newTypedRecordRetriever[*GenericRecord](ctx, db, tableName, recordType, nil, opts)
}

// NewRecordRetrieverWithWorkers creates a retriever, as NewRecordRetriever
// does, with the given worker list. A nil list is the connection's own
// worker addresses, the default; NewWorkerListEmpty declines multi-head for
// this retriever.
func NewRecordRetrieverWithWorkers(ctx context.Context, db *Kinetica, tableName string, recordType *Type,
	workers *WorkerList) (*RecordRetriever, error) {
	return newTypedRecordRetriever[*GenericRecord](ctx, db, tableName, recordType, workers, nil)
}

// NewRecordRetrieverWithOptions creates a retriever, as NewRecordRetriever
// does, with the given worker list (see NewRecordRetrieverWithWorkers) and
// retrieval options (nil for none).
func NewRecordRetrieverWithOptions(ctx context.Context, db *Kinetica, tableName string, recordType *Type,
	workers *WorkerList, options map[string]string) (*RecordRetriever, error) {
	return newTypedRecordRetriever[*GenericRecord](ctx, db, tableName, recordType, workers, options)
}

// NewTypedRecordRetriever creates a retriever returning the records of
// tableName, which are of recordType, decoded as values of T. workers and
// options are as for NewRecordRetrieverWithOptions. It fails when T cannot be
// decoded from recordType's records, as NewRecordRetriever fails.
func NewTypedRecordRetriever[T any](ctx context.Context, db *Kinetica, tableName string, recordType *Type,
	workers *WorkerList, options map[string]string) (*TypedRecordRetriever[T], error) {
	return newTypedRecordRetriever[T](ctx, db, tableName, recordType, workers, options)
}

// newTypedRecordRetriever makes every retriever: the constructors above
// all call it.
func newTypedRecordRetriever[T any](ctx context.Context, db *Kinetica, tableName string, recordType *Type,
	workers *WorkerList, options map[string]string) (*TypedRecordRetriever[T], error) {
	if db == nil {
		return nil, NewError(KindConfig, "No connection given for record retrieval")
	}
	if recordType == nil {
		return nil, NewError(KindConfig, "No record type given for record retrieval")
	}
	// Records of T must decode from recordType's; checked now rather than at
	// the first lookup
	if _, err := decodeRecords[T](recordType, nil); err != nil {
		return nil, err
	}
	log := db.log().Sugar()

	r := &TypedRecordRetriever[T]{}
	c := &r.retrieverCore
	c.kinetica = db
	c.tableName = tableName
	c.recordType = recordType
	c.rankSeed = maphash.MakeSeed()
	c.monitor = make(chan struct{}, 1)
	c.options = maps.Clone(options)
	if c.options == nil {
		c.options = map[string]string{}
	}

	// Keep track of how many times the connection has switched clusters,
	// and which one it is on, to tell later whether it failed over
	c.cluster = clusterPositionOf(db)

	// Check whether the table is replicated; if that cannot be found out,
	// it is taken not to be. The table may not exist yet: the retriever may
	// well be created before it is.
	response, err := db.ShowTable(withOwnRead(ctx), &ShowTableRequest{TableName: tableName, Options: map[string]string{}})
	if err != nil {
		log.Debugf("Could not read table '%s' for record retrieval: %v", tableName, err)
	} else if len(response.TableDescriptions) == 0 {
		// Only a /show/table failure is passed over; a response without a
		// table description fails the construction
		return nil, NewError(KindConfig, "index out of range [0] with length 0")
	} else {
		c.tableReplicated = slices.Contains(response.TableDescriptions[0], "REPLICATED")
	}

	// With no worker list given, use the rank URLs the connection has
	// resolved, as the bulk inserter does: they were filtered by the
	// connection's hostname regex, and carry the empty slots of removed
	// ranks. They are acquired, not read as held: the first retriever built
	// after connecting, or after a failover, then waits for the arrival's
	// probe, and does not start on addresses nothing has verified only to
	// rebuild on its first lookup. A nil list does not decline multi-head;
	// NewWorkerListEmpty does.
	if workers == nil {
		workers = newWorkerListFromSnapshot(db.acquireMultiHeadState(ctx, false))
		if workers.IsEmpty() {
			log.Info("No worker rank URLs available for record retrieval; using head node instead.")
		}
	} else {
		workers = &WorkerList{URLs: slices.Clone(workers.URLs), disableMultiHead: workers.disableMultiHead}
	}
	c.workerList = workers

	// Multi-head lookups are usable if they are turned on at the server and
	// the rank URLs are reachable from this client
	multiHead := !workers.IsEmpty()

	if c.shardKeyBuilder, err = NewRecordKeyBuilder(recordType); err != nil {
		return nil, err
	}

	var workerURLs []*url.URL
	if multiHead {
		workerURLs = slices.Clone(workers.URLs)
	}

	// Remember the multi-head state the URLs came from, to tell a change
	// after a failover, fail-back or rebalance
	c.lastSnapshot = db.currentMultiHeadState()

	// Publish the initial routing state as one value. The shard mapping is
	// not known yet: it is fetched below and published on its own.
	c.routing.Store(newRetrieverRouting(multiHead, workerURLs, nil))

	if multiHead {
		// Fetch the shard mapping that goes with these URLs. A missing
		// mapping is reported when a lookup needs it.
		if _, err := c.updateShardMapping(ctx, false); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// GetKinetica returns the connection records are retrieved through.
func (r *TypedRecordRetriever[T]) GetKinetica() *Kinetica {
	return r.kinetica
}

// GetTableName returns the name of the table records are retrieved from.
func (r *TypedRecordRetriever[T]) GetTableName() string {
	return r.tableName
}

// GetType returns the type of the table's records.
func (r *TypedRecordRetriever[T]) GetType() *Type {
	return r.recordType
}

// IsTableReplicated reports whether the table was found to be replicated
// when the retriever was created.
func (r *TypedRecordRetriever[T]) IsTableReplicated() bool {
	return r.tableReplicated
}

// GetShardColumnNames returns the names of the key columns key values are
// given for, in key order: the table's shard key, or its primary key when it
// has no shard key.
func (r *TypedRecordRetriever[T]) GetShardColumnNames() []string {
	return r.shardKeyBuilder.ColumnNames()
}

// IsUsingHeadRank reports whether the retriever reads through the head rank
// only, not using the server's key lookup on the worker ranks. A rebuild
// after a failover or a rebalance can change it.
func (r *TypedRecordRetriever[T]) IsUsingHeadRank() bool {
	return !r.routing.Load().multiHead
}

// IsDoingWorkerLookup reports whether the retriever looks keys up on the
// worker ranks. It does not reflect that a retrieval of a sharded table
// without keys goes through the head node.
func (r *TypedRecordRetriever[T]) IsDoingWorkerLookup() bool {
	return r.routing.Load().multiHead
}

// GetOptions returns a copy of the options passed to every retrieval.
func (r *TypedRecordRetriever[T]) GetOptions() map[string]string {
	return r.getOptions()
}

// SetOptions sets the options passed to every retrieval, a copy of options
// (nil for none). A retrieval's expression and fast index lookup are set by
// the retriever.
func (r *TypedRecordRetriever[T]) SetOptions(options map[string]string) {
	options = maps.Clone(options)
	if options == nil {
		options = map[string]string{}
	}
	r.optionsMu.Lock()
	defer r.optionsMu.Unlock()
	r.options = options
}

// getOptions returns a copy of the retrieval options.
func (c *retrieverCore) getOptions() map[string]string {
	c.optionsMu.RLock()
	defer c.optionsMu.RUnlock()
	return maps.Clone(c.options)
}

// sortOptions are the retrieval options that ask the server to sort the
// records: sort_by, of /get/records and /get/records/bycolumn, and order_by,
// of the latter. An empty value asks for no sort.
var sortOptions = []string{"sort_by", "order_by"}

// sorts says the retrieval options ask the server to sort the records. A
// worker rank refuses a sorted retrieval, so one reads through the head
// rank whatever the table (see prepareRetrieval).
func (c *retrieverCore) sorts() bool {
	c.optionsMu.RLock()
	defer c.optionsMu.RUnlock()
	for _, key := range sortOptions {
		if c.options[key] != "" {
			return true
		}
	}
	return false
}

// GetByKey retrieves the records with the given key values that match
// expression, decoded.
//
// It works in four modes, by what is given:
//   - key values only: a lookup on the worker rank holding the records of
//     the key;
//   - key values and an expression: the same, filtered by the expression;
//   - an expression only: the records matching it, through the head rank
//     (any live worker rank, for a replicated table);
//   - neither: every record of the table, through the head rank.
//
// In every mode, a retrieval the options ask the server to sort (sort_by)
// is read through the head rank, since a worker rank does not sort.
//
// The key values are one per key column, in key order: the table's shard
// key, or its primary key when it has none (see GetShardColumnNames). Each
// must be of the type its column takes, as RecordKeyBuilder.BuildExpression
// describes; a value of another type fails before anything is sent. An
// empty expression is none. The response's Info is empty.
func (r *TypedRecordRetriever[T]) GetByKey(ctx context.Context, keyValues []ShardKeyValue,
	expression string) (*GetRecordsTypedResponse[T], error) {
	return r.GetByKeyWithOffset(ctx, keyValues, expression, 0)
}

// GetByKeyWithOffset retrieves records as GetByKey does, starting at offset
// within the result.
//
// A replicated table's worker rank is chosen by the lookup's whole filter,
// the key's and the expression together: every call with one filter goes to
// one rank, whatever its offset, whatever other lookups are made between two
// of its pages, and from whichever goroutine, so a result read page by page
// is read in one rank's order. Different filters are spread over the live
// ranks, and so are different retrievers with one filter. A filter moves to
// another rank only when the set of live ranks changes, as it may after a
// failover or when a rank joins or leaves the cluster; pages read on either
// side of such a change may repeat or skip records.
//
// A retrieval retried after a recovery is retried at the same offset, and
// the retries are not bounded but by ctx.
func (r *TypedRecordRetriever[T]) GetByKeyWithOffset(ctx context.Context, keyValues []ShardKeyValue,
	expression string, offset int64) (_ *GetRecordsTypedResponse[T], err error) {
	ctx, span := r.kinetica.tracer.Start(ctx, "kinetica.RecordRetriever.GetByKeyWithOffset()")
	defer endSpan(span, &err)
	return r.getByKey(ctx, keyValues, expression, offset, EndOfSet, nil)
}

// getByKey retrieves up to limit records as GetByKeyWithOffset does. pin, of
// a paged lookup that drew its own worker rank, has the page read from that
// rank; nil leaves the rank to the lookup's filter or key.
func (r *TypedRecordRetriever[T]) getByKey(ctx context.Context, keyValues []ShardKeyValue, expression string,
	offset, limit int64, pin *retrievalPin) (*GetRecordsTypedResponse[T], error) {
	c := &r.retrieverCore
	return runRetrieval(ctx, c, keyValues, expression, offset, pin,
		func(ctx context.Context, attempt retrievalAttempt) (*GetRecordsTypedResponse[T], error) {
			options := c.getOptions()
			if attempt.expression != "" {
				options[RecordRetrieverOptionKeys.Expression] = attempt.expression
				if attempt.keyValuesGiven {
					options[RecordRetrieverOptionKeys.FastIndexLookup] = RecordRetrieverOptionKeys.True
				}
			}
			request := &GetRecordsRequest{TableName: c.tableName, Offset: attempt.offset, Limit: limit,
				Encoding: "binary", Options: options}

			var raw *GetRecordsResponse
			var err error
			if !attempt.doWorkerLookup {
				c.kinetica.log().Sugar().Debugf("Retrieving records from rank-0 with <%s>", attempt.expressionText())
				raw, err = c.kinetica.GetRecords(ctx, request)
			} else {
				worker := attempt.pinnedWorker
				if worker == nil {
					var err2 error
					if worker, err2 = c.selectWorkerURL(attempt.routing, keyValues, attempt.expression); err2 != nil {
						return nil, err2
					}
				}
				c.kinetica.log().Sugar().Debugf("Retrieving records from <%s/get/records> with <%s>",
					trimmedURL(worker), attempt.expressionText())
				raw, err = c.kinetica.GetRecordsFromURL(ctx, trimmedURL(worker), request)
			}
			if err != nil {
				return nil, err
			}

			// Shard rebalancing is under way at the server if it rerouted the
			// data; the shard mapping needs updating
			if isDataRerouted(raw.Info) {
				c.refreshAfterReroute(ctx)
			}

			data, err := decodeRecords[T](c.recordType, raw.RecordsBinary)
			if err != nil {
				return nil, err
			}
			return &GetRecordsTypedResponse[T]{TableName: raw.TableName, TypeName: raw.TypeName,
				TypeSchema: raw.TypeSchema, Data: data, TotalNumberOfRecords: raw.TotalNumberOfRecords,
				HasMoreRecords: raw.HasMoreRecords, Info: map[string]string{}}, nil
		})
}

// GetColumnsByKey retrieves the given columns (which may be expressions, or
// "*" for every column) of the records with the given key values that match
// expression, typed by the response. The key values and expression are as for
// GetByKey, and route the read as they route GetByKey's. No fast index lookup
// is asked for, and the response's Info is passed on.
func (r *TypedRecordRetriever[T]) GetColumnsByKey(ctx context.Context, columns []string, keyValues []ShardKeyValue,
	expression string) (*GetRecordsByColumnTypedResponse, error) {
	return r.GetColumnsByKeyWithOffset(ctx, columns, keyValues, expression, 0)
}

// GetColumnsByKeyWithOffset retrieves columns as GetColumnsByKey does,
// starting at offset within the result; see GetByKeyWithOffset.
func (r *TypedRecordRetriever[T]) GetColumnsByKeyWithOffset(ctx context.Context, columns []string,
	keyValues []ShardKeyValue, expression string, offset int64) (_ *GetRecordsByColumnTypedResponse, err error) {
	ctx, span := r.kinetica.tracer.Start(ctx, "kinetica.RecordRetriever.GetColumnsByKeyWithOffset()")
	defer endSpan(span, &err)
	c := &r.retrieverCore
	return runRetrieval(ctx, c, keyValues, expression, offset, nil,
		func(ctx context.Context, attempt retrievalAttempt) (*GetRecordsByColumnTypedResponse, error) {
			options := c.getOptions()
			if attempt.expression != "" {
				options[RecordRetrieverOptionKeys.Expression] = attempt.expression
			}
			request := &GetRecordsByColumnRequest{TableName: c.tableName, ColumnNames: slices.Clone(columns),
				Offset: attempt.offset, Limit: EndOfSet, Encoding: "binary", Options: options}

			var raw *GetRecordsByColumnResponse
			var err error
			if !attempt.doWorkerLookup {
				c.kinetica.log().Sugar().Debugf("Retrieving records from rank-0 with <%s>", attempt.expressionText())
				raw, err = c.kinetica.GetRecordsByColumn(ctx, request)
			} else {
				worker, err2 := c.selectWorkerURL(attempt.routing, keyValues, attempt.expression)
				if err2 != nil {
					return nil, err2
				}
				c.kinetica.log().Sugar().Debugf("Retrieving records from <%s/get/records/bycolumn> with <%s>",
					trimmedURL(worker), attempt.expressionText())
				raw, err = c.kinetica.GetRecordsByColumnFromURL(ctx, trimmedURL(worker), request)
			}
			if err != nil {
				return nil, err
			}

			if isDataRerouted(raw.Info) {
				c.refreshAfterReroute(ctx)
			}
			return decodeGetRecordsByColumnResponse(raw)
		})
}

// refreshAfterReroute updates the shard mapping and worker URLs after a
// retrieval the server answered but rerouted, which it does while shards are
// being rebalanced. The records were read correctly all the same, so a
// failure to update is logged rather than returned, and the update is left
// owed: the next lookup makes it before routing, and routing recovers once
// the shard mapping can be fetched again.
func (c *retrieverCore) refreshAfterReroute(ctx context.Context) {
	if _, err := c.updateShardMapping(ctx, true); err != nil {
		c.kinetica.log().Sugar().Warnf("Could not update the worker queues after the server reported rerouted data: %s",
			ErrorMessage(err))
		c.rebuildOwed.Store(true)
	}
}

// retrievalAttempt is what one attempt at a retrieval is routed by.
type retrievalAttempt struct {
	// routing is the routing state, loaded once for the attempt.
	routing *retrieverRouting
	// doWorkerLookup is whether to read from a worker rank.
	doWorkerLookup bool
	// expression is the filter: the key's, the caller's, or both.
	expression string
	// keyValuesGiven is whether key values were given.
	keyValuesGiven bool
	// offset is the offset to read from.
	offset int64
	// pinnedWorker is the worker rank a paged lookup drew for its pages, nil
	// when the filter or the key chooses the rank.
	pinnedWorker *url.URL
}

// retrievalPin binds a paged lookup to the worker rank drawn for it. Both
// fields are nil until a page has been read from a drawn rank; then they
// are the rank, and the routing state it was drawn from, the only one the
// rank is right against.
type retrievalPin struct {
	routing *retrieverRouting
	worker  *url.URL
}

// expressionText returns the filter as the debug log shows it, "null" for
// none.
func (a retrievalAttempt) expressionText() string {
	if a.expression == "" {
		return "null"
	}
	return a.expression
}

// runRetrieval runs a retrieval: it routes an attempt, makes it, and when it
// fails other than for authorization, recovers (see handleRetrievalError)
// and retries at the same offset if the recovery changed anything. pin,
// when not nil, is a paged lookup's: an attempt that
// reads a replicated table through the workers draws a rank at random among
// the live ones, and the page read from it binds the pin to that rank and
// to the routing state it was drawn from. Bound, the retrieval fails,
// rather than be routed anew, once the routing state is another, and is not
// retried after a recovery, since a page from another rank could repeat or
// skip records; until then it is retried as any retrieval is, with a fresh
// draw.
//
// The errors of a retried retrieval nest: a retry that fails is reported as
// "<failure>; the retry after recovery also failed: <retry's error>", the
// original failure kept as the cause, since it is the diagnosis. That is
// built from the failures of the attempts in turn, each by its message
// alone, without its kind. Nothing bounds the retries but ctx: once it ends,
// a failure is reported without a recovery.
func runRetrieval[R any](ctx context.Context, c *retrieverCore, keyValues []ShardKeyValue, expression string,
	offset int64, pin *retrievalPin,
	try func(ctx context.Context, attempt retrievalAttempt) (R, error)) (R, error) {
	var zero R
	var retried []error
	fail := func(err error) (R, error) {
		for i := len(retried) - 1; i >= 0; i-- {
			err = NewCausedError(ErrorMessage(retried[i])+"; the retry after recovery also failed: "+ErrorMessage(err),
				retried[i])
		}
		return zero, err
	}

	for {
		// An update owed, one that gave up when the connection moved under it
		// or failed after rerouted data, is made before routing; should it
		// fail, it stays owed, and the attempt is routed as things are
		if c.rebuildOwed.Load() {
			if _, err := c.updateShardMapping(ctx, true); err != nil {
				c.kinetica.log().Sugar().Debugf("Could not update the worker queues owed: %s", ErrorMessage(err))
			}
		}
		// Route this attempt entirely by one routing state: a rebuild
		// running alongside publishes a new one, and the attempt goes where
		// the state it was routed by said
		attempt := retrievalAttempt{routing: c.routing.Load(), offset: offset}
		var err error
		attempt.doWorkerLookup, attempt.expression, attempt.keyValuesGiven, err =
			c.prepareRetrieval(attempt.routing, keyValues, expression)
		if err != nil {
			// A bad key value is reported directly: never retried, and never
			// the cause of a shard mapping refresh
			return fail(err)
		}
		if pin != nil {
			switch {
			case pin.routing != nil:
				// A rank drawn for a lookup is only right against the
				// routing state it was drawn from
				if attempt.routing != pin.routing {
					return fail(NewError(KindAPI, fmt.Sprintf("The lookup cannot go on from rank %s: the cluster or shard "+
						"mapping changed during it", trimmedURL(pin.worker))))
				}
				// The pass stays on its rank whatever the options have come
				// to ask since: a sort set during it is asked of the rank,
				// which refuses it, rather than moving the remaining pages
				// to the head node in another order
				attempt.doWorkerLookup, attempt.pinnedWorker = true, pin.worker
			case attempt.doWorkerLookup && c.tableReplicated:
				// The rank is drawn with the first page, at random among
				// the live ranks, so that lookups with one filter are
				// spread over them
				if attempt.pinnedWorker, err = attempt.routing.liveWorkerURLFor(rand.Uint64()); err != nil {
					return fail(err)
				}
			}
		}

		attemptTime := time.Now().UnixMilli()
		cluster := c.getCurrentCluster()

		result, err := try(ctx, attempt)
		if err == nil {
			// The page read from a drawn rank binds the lookup to it
			if pin != nil && pin.routing == nil && attempt.pinnedWorker != nil {
				pin.routing, pin.worker = attempt.routing, attempt.pinnedWorker
			}
			return result, nil
		}
		// Any permission problem is passed on as it is
		if KindOf(err) == KindUnauthorized {
			return fail(err)
		}
		if ctx.Err() != nil {
			return fail(NewCausedError(ErrorMessage(err), err))
		}

		retry, err2 := c.handleRetrievalError(ctx, err, cluster, attemptTime)
		if err2 != nil {
			return fail(err2)
		}
		if !retry {
			return fail(NewCausedError(ErrorMessage(err), err))
		}
		// A page held to one rank is not tried again: the routing was
		// rebuilt, so the rank may be gone. One not yet held, the first,
		// is: it draws afresh
		if pin != nil && pin.routing != nil {
			return fail(NewCausedError(fmt.Sprintf("The lookup cannot go on from rank %s after a change of cluster or "+
				"shard mapping: %s", trimmedURL(pin.worker), ErrorMessage(err)), err))
		}
		// Retried at the caller's offset, so that a page read across a
		// recovery is the page asked for, and with the caller's expression
		// rather than the composite one
		retried = append(retried, err)
	}
}

// prepareRetrieval decides where a retrieval goes and builds its filter: it
// returns whether to read from a worker rank, the filter, and whether key
// values were given.
//
// A retrieval the server is to sort reads through the head rank whatever
// the table, since a worker rank refuses to sort. Otherwise, without key
// values a retrieval reads through the head rank, unless the table is
// replicated and an expression is given. Key values need a keyed table;
// they become a filter, joined with the expression if there is one.
func (c *retrieverCore) prepareRetrieval(routing *retrieverRouting, keyValues []ShardKeyValue,
	expression string) (bool, string, bool, error) {
	doWorkerLookup := routing.multiHead && !c.sorts()
	composite := expression
	keyValuesGiven := len(keyValues) > 0

	if !keyValuesGiven {
		// The head rank, if the table is [randomly] sharded and no keys are
		// given, or if it is replicated and no expression is given either
		if !c.tableReplicated || expression == "" {
			doWorkerLookup = false
		}
		return doWorkerLookup, composite, false, nil
	}

	// Key values given for a table with no key columns to take them
	if !c.shardKeyBuilder.HasKey() {
		return false, "", false, NewError(KindConfig,
			"Cannot associate the specified keyValues with columns, as the table has no primary or shard key.")
	}

	// The key's filter, for a sharded or a replicated keyed table
	keyExpression, err := c.shardKeyBuilder.BuildExpression(keyValues)
	if err != nil {
		return false, "", false, err
	}
	if keyExpression != "" {
		if expression == "" {
			composite = keyExpression
		} else {
			composite = "(" + keyExpression + ") and (" + expression + ")"
		}
	}
	return doWorkerLookup, composite, true, nil
}

// handleRetrievalError recovers from a failed retrieval and decides whether
// to retry.
//
//  1. A failover trigger (an exit, or a connection failure) fails over to
//     another cluster of the HA ring, if the cluster the attempt was made on
//     is known. Anything else, a server error such as a bad filter, an HTTP
//     failure or an unroutable key, does not. Nor does a trigger after the
//     poller failed the connection back from that cluster, to a primary found
//     ready: the rebuild below routes the retry there. Failing over from the
//     cluster left instead, with a switch count the fail-back did not move,
//     would walk back to it, circle back, and fail the lookup.
//  2. Whatever the failure, the shard mapping and worker URLs are refreshed,
//     since a failure may be the symptom of a changed cluster. A failure
//     unrelated to the cluster still costs an /admin/show/shards call, and is
//     retried if the mapping happens to have changed.
//
// It returns whether to retry: if the failover succeeded, the queues were
// updated, or the shard mapping was updated after the attempt began. It
// fails, with a connection error caused by err, when the failover has run
// out of clusters.
func (c *retrieverCore) handleRetrievalError(ctx context.Context, err error, cluster clusterPosition,
	attemptTime int64) (bool, error) {
	log := c.kinetica.log().Sugar()
	failedOver := false
	if isRetrievalFailoverTrigger(err) {
		log.Warnf("Caught a server exit or had other connection failure: %s", ErrorMessage(err))
		now := clusterPositionOf(c.kinetica)
		switch {
		case cluster.headURL == nil:
		case cluster.failedBackTo(now):
			log.Debugf("The lookup was routed for cluster %s, which the connection has since failed back from to %s; "+
				"not failing over", cluster.headURL, urlText(now.headURL))
		default:
			if err2 := c.forceFailover(ctx, cluster.headURL, cluster.switches); err2 != nil {
				// Every cluster in the ring has been tried; report what
				// actually failed: the failure's own text, then why the
				// switch failed, marked as a connection failure, with the
				// failure as its cause
				return false, newErrorWithCause(KindConnection, describeFailure(err)+"; "+ErrorMessage(err2), err)
			}
			failedOver = true
		}
	} else {
		log.Debugf("Caught Kinetica error: %v", err)
	}
	log.Debugf("Did failover succeed? %v", failedOver)

	// A failure to rebuild must not displace the failure being recovered
	// from; it is reported, and the queues are left as they are
	log.Debug("Updating worker queues")
	updated, err2 := c.updateShardMapping(ctx, true)
	if err2 != nil {
		log.Warnf("Could not update the worker queues while recovering from <%s>: %s", ErrorMessage(err), ErrorMessage(err2))
		updated = false
	}
	log.Debugf("Did we update the worker queue? %v", updated)

	retry := failedOver || updated || attemptTime < c.shardUpdateTime.Load()
	log.Debugf("'retry' value: %v", retry)
	return retry, nil
}

// getCurrentCluster returns where this retriever last saw the connection:
// the cluster's head node URL, and the connection's switches and moves.
func (c *retrieverCore) getCurrentCluster() clusterPosition {
	c.haMu.Lock()
	defer c.haMu.Unlock()
	return c.cluster
}

// recordCluster records where the connection is: its head node URL and its
// count of cluster switches.
func (c *retrieverCore) recordCluster(cluster clusterPosition) {
	c.haMu.Lock()
	defer c.haMu.Unlock()
	c.cluster = cluster
}

// forceFailover asks the connection to fail over to another cluster, and
// records where it ended up. The choice of cluster is the connection's;
// oldURL and oldClusterSwitches, what this retriever saw before the failing
// attempt, let callers failing together switch once.
func (c *retrieverCore) forceFailover(ctx context.Context, oldURL *url.URL, oldClusterSwitches int) error {
	if err := acquireLock(ctx, c.monitor, "the record retriever"); err != nil {
		return err
	}
	defer releaseLock(c.monitor)
	if _, err := c.kinetica.switchURL(ctx, oldURL, oldClusterSwitches); err != nil {
		return err
	}
	c.recordCluster(clusterPositionOf(c.kinetica))
	return nil
}

// updateShardMapping updates the shard mapping and, if reconstruct, rebuilds
// the worker URLs. It returns whether the shard mapping was updated.
func (c *retrieverCore) updateShardMapping(ctx context.Context, reconstruct bool) (bool, error) {
	if err := acquireLock(ctx, c.monitor, "the record retriever"); err != nil {
		return false, err
	}
	defer releaseLock(c.monitor)
	return c.updateShardMappingLocked(ctx, reconstruct, true)
}

// updateShardMappingLocked is updateShardMapping for a caller holding the
// monitor.
//
// With the shard version unchanged and the connection's multi-head snapshot
// the one the URLs were built from, nothing has moved, and only a rebuild
// asked for is attempted. Otherwise the new mapping is recorded, and the
// URLs rebuilt if asked for, re-probing the cluster when the shard version
// changed.
//
// publish is whether a newly fetched mapping is published on its own. The
// rebuild, about to publish a whole routing state of its own, passes false
// and takes the mapping from pendingRoutingTable, so a mapping is never
// published with URLs it does not describe. For the same reason a mapping is
// handed to a rebuild that follows, and published on its own only when the
// URLs are not rebuilt: published first, it would route lookups by the new
// cluster's mapping to the old cluster's ranks until the rebuild publishes.
//
// And for the same reason, what it reads must describe one cluster: the
// connection's position is read before the mapping is fetched, and found
// again after each read. A connection that moved meanwhile, failing over
// inside the request or failed back by the poller while the rebuild probes,
// may have answered from another cluster than the next read comes from.
// Nothing is then published, and the next lookup rebuilds first (see
// stillAt).
func (c *retrieverCore) updateShardMappingLocked(ctx context.Context, reconstruct, publish bool) (bool, error) {
	log := c.kinetica.log().Sugar()
	reconstruct = reconstruct && c.routing.Load().multiHead
	log.Debugf("Reconstruct worker URLs?: %v", reconstruct)

	// The latest shard mapping; this request may fail over
	at := clusterPositionOf(c.kinetica)
	shards, err := c.kinetica.AdminShowShards(withOwnRead(ctx), &AdminShowShardsRequest{Options: map[string]string{}})
	if err != nil {
		// Only a connection failure gives up quietly; anything else, an
		// HTTP failure included, is reported
		if isRetrievalConnectionFailure(err) {
			log.Debugf("Had connection failure: %v", err)
			return false, nil
		}
		return false, err
	}
	if !c.stillAt(at) {
		return false, nil
	}

	mappingChanged := c.shardVersion.Load() != shards.Version
	// An update owed is made whole, whatever the version and the snapshot
	// say: the one that gave up may have recorded either
	if !mappingChanged && !c.rebuildOwed.Load() {
		// Also check whether the connection moved to another cluster, or
		// re-probed this one, since the URLs were last built
		current := c.kinetica.currentMultiHeadState()
		if current == c.lastSnapshot {
			log.Debug("Same cluster and shard version")
			if reconstruct {
				return c.rebuildWorkerURLsLocked(ctx, at, false, nil)
			}
			log.Debug("Returning false")
			return false, nil
		}
		// Record the snapshot now current, so the next call compares
		// against it rather than against the one left behind; the cluster
		// it belongs to is recorded below
		c.lastSnapshot = current
	}

	// The new shard version, and when it was updated
	c.shardVersion.Store(shards.Version)
	c.shardUpdateTime.Store(time.Now().UnixMilli())

	// Record the new mapping
	routingTable := make([]int32, len(shards.Rank))
	for i, rank := range shards.Rank {
		routingTable[i] = int32(rank)
	}
	c.pendingRoutingTable = routingTable

	// The cluster that answered, which the request may have failed over to
	c.recordCluster(at)

	rebuilt := false
	if reconstruct {
		rebuilt, err = c.rebuildWorkerURLsLocked(ctx, at, mappingChanged, routingTable)
	}
	if publish && !rebuilt {
		// Not after a rebuild that gave up when the connection moved
		if !c.stillAt(at) {
			return false, err
		}
		c.routing.Store(c.routing.Load().withRoutingTable(routingTable))
	}
	if err != nil {
		return false, err
	}
	if publish {
		c.rebuildOwed.Store(false)
	}
	log.Debug("Returning true")
	return true, nil
}

// stillAt reports whether the connection is still at at, the position read
// before what the caller has read since. If it is not, those reads may
// describe two clusters: it records that a rebuild is owed, which the next
// lookup makes first. Caller holds the monitor.
func (c *retrieverCore) stillAt(at clusterPosition) bool {
	now := clusterPositionOf(c.kinetica)
	if now.same(at) {
		return true
	}
	c.kinetica.log().Sugar().Debugf("The connection moved from %s to %s while the worker URLs were being updated; "+
		"publishing nothing, and rebuilding before the next lookup", urlText(at.headURL), urlText(now.headURL))
	c.rebuildOwed.Store(true)
	return false
}

// rebuildWorkerURLsLocked rebuilds the worker URLs for the cluster the
// connection is on now, for a caller holding the monitor. at is the
// connection's position the caller read before it fetched the shard mapping:
// should the connection have moved from it by the time the rank addresses
// are read, or the mapping that goes with them fetched, nothing is published
// (see stillAt). topologyMayHaveMoved is what the caller
// observed: true when the server reported a shard mapping change, so the
// connection re-probes before answering; false after a cluster change, which
// the switch already probed. routingTable is a mapping the caller has fetched
// and not published, nil for none. It returns whether the URLs were rebuilt.
//
// The new routing state, URLs and the mapping fetched for them, is published
// with one store. A failure to fetch that mapping that is reported leaves
// the new worker list recorded, but the routing state as it was. A
// connection failure is not reported: the fetch gives up quietly, and the
// new URLs are published with the mapping the caller passed, or else the
// one in force, as long as the connection has not moved.
func (c *retrieverCore) rebuildWorkerURLsLocked(ctx context.Context, at clusterPosition, topologyMayHaveMoved bool,
	routingTable []int32) (bool, error) {
	log := c.kinetica.log().Sugar()
	if c.workerList == nil {
		return false, NewError(KindConfig, "No worker list exists!")
	}
	// A list declining multi-head is the caller's choice, never replaced
	if c.workerList.disablesMultiHead() {
		log.Debug("Worker list declines multi-head; not rebuilding")
		return false, nil
	}

	// The current cluster's addresses, and the list built from that answer,
	// the cluster's at at
	snapshot := c.kinetica.acquireMultiHeadState(ctx, topologyMayHaveMoved)
	if !c.stillAt(at) {
		return false, nil
	}
	workers := newWorkerListFromSnapshot(snapshot)
	// Lists are equal when they name the same ranks, removed ones included,
	// host names resolved: a caller's list naming the cluster's workers by
	// other names is kept
	if c.workerList.equal(ctx, workers) {
		log.Debug("Worker list remained the same; returning false")
		return false, nil
	}

	// Record the list, and the exact answer it came from
	previousWorkers, previousSnapshot := c.workerList, c.lastSnapshot
	c.workerList = workers
	c.lastSnapshot = snapshot
	multiHead := !workers.IsEmpty()

	// Fetch the mapping for the new URLs without publishing it on its own.
	// The fetch leaves nothing pending when the shard version has not moved,
	// and the caller's mapping, or else the one in force, then applies.
	if routingTable == nil {
		routingTable = c.routing.Load().routingTable
	}
	if multiHead {
		c.pendingRoutingTable = nil
		if _, err := c.updateShardMappingLocked(ctx, false, false); err != nil {
			return false, err
		}
		if c.pendingRoutingTable != nil {
			routingTable = c.pendingRoutingTable
		}
	}
	// Everything was read at at, or nothing is published, and the list
	// recorded is the URLs' again
	if !c.stillAt(at) {
		c.workerList, c.lastSnapshot = previousWorkers, previousSnapshot
		return false, nil
	}

	c.routing.Store(newRetrieverRouting(multiHead, slices.Clone(workers.URLs), routingTable))
	log.Debug("Worker list was updated, returning true")
	return true, nil
}

// selectWorkerURL selects the worker rank to look up on, from the routing
// state the attempt is routed by: for a replicated table the live rank its
// filter chooses, and otherwise the one holding the shard of the key.
// expression is the lookup's whole filter, the key's and the caller's.
func (c *retrieverCore) selectWorkerURL(routing *retrieverRouting, keyValues []ShardKeyValue,
	expression string) (*url.URL, error) {
	if c.tableReplicated {
		// Every page of one lookup must come from one worker, in case the
		// records are in a different order on different workers. The worker
		// is therefore chosen by the lookup's filter, not remembered between
		// calls: other lookups, or other goroutines, between two pages do not
		// change it.
		return routing.liveWorkerURLFor(maphash.String(c.rankSeed, expression))
	}

	// A sharded table: the key's shard decides the worker
	key, err := c.shardKeyBuilder.Build(keyValues)
	if err != nil {
		return nil, NewCausedError(
			"Unable to calculate the shard value; please check data for unshardable values: "+ErrorMessage(err), err)
	}
	if len(routing.routingTable) == 0 {
		return nil, NewError(KindAPI, fmt.Sprintf(
			"No shard mapping is available for table '%s'; cannot route the lookup to a worker rank.", c.tableName))
	}
	if key == nil {
		// A table without a key has had its key values refused
		return nil, NewError(KindInternal, "no shard key to route the lookup by")
	}
	// A rank of 0 in the mapping is index -1, which liveWorkerURL refuses
	return routing.liveWorkerURL(key.Route(routing.routingTable))
}

// liveWorkerURLFor returns the live worker rank that hash, of a lookup's
// filter, chooses: the same rank for the same hash as long as the live ranks
// are the same, and one of the ranks live now, by the same rule, once they
// are not. It fails when no rank is live.
func (routing *retrieverRouting) liveWorkerURLFor(hash uint64) (*url.URL, error) {
	live := uint64(len(routing.liveWorkerIndices))
	if live == 0 {
		return nil, NewError(KindAPI, fmt.Sprintf("No live worker rank is available for record retrieval; all %d "+
			"worker rank slot(s) are empty (removed ranks)", len(routing.workerURLs)))
	}
	return routing.workerURLs[routing.liveWorkerIndices[hash%live]], nil
}

// liveWorkerURL returns the worker rank at index, as the shard mapping gives
// it. It fails for an index past either end of the list, and for the empty
// slot a removed rank leaves.
func (routing *retrieverRouting) liveWorkerURL(index int) (*url.URL, error) {
	count := len(routing.workerURLs)
	if index < 0 || index >= count {
		return nil, NewError(KindAPI, fmt.Sprintf("Sharded worker index is out of bound: %d (# worker ranks %d)",
			index, count))
	}
	if routing.workerURLs[index] == nil {
		return nil, NewError(KindAPI, fmt.Sprintf("Worker rank with index %d has been removed from the cluster; "+
			"it cannot serve records (# worker ranks %d); the shard mapping may need to be updated", index, count))
	}
	return routing.workerURLs[index], nil
}
