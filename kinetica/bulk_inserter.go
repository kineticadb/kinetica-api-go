package kinetica

// The BulkInserter: shard-aware, multi-head ingest.
//
// Records are routed to the worker rank that owns their shard and buffered
// in striped per-rank queues. A stripe that reaches the batch size is cut and
// handed to background flush workers, which encode the batch, send it
// straight to the rank, retry and fail over, and report what failed through
// an error queue. Backpressure comes from a bounded number of in-flight
// permits. The pieces are spread over these files:
//
//   - bulk_inserter.go: options, results, constructors and the public API
//   - bulk_routing.go: the routing state, the queues and record routing
//   - bulk_encode.go: the /insert/records body, records and JSON batches
//   - bulk_pipeline.go: the flush workers, sending, retries and the queues
//     of errors and warnings, the timed flush
//   - bulk_failover.go: HA failover, fail-back and shard mapping changes
//
// # Example
//
//	opts := kinetica.NewBulkInserterOptions().SetUpdateOnExistingPK(true)
//	inserter, err := kinetica.NewBulkInserterWithOptions(db, "my_schema.my_table", 50000, 16, opts)
//	if err != nil { ... }
//	for i := 0; i < 1_000_000; i++ {
//	    if err := inserter.Insert(map[string]any{"id": i, "name": fmt.Sprintf("name_%d", i)}); err != nil { ... }
//	}
//	if err := inserter.Close(); err != nil { ... }
//	for _, e := range inserter.DrainErrors() { log.Print(e) }

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// Insert options
// ============================================================================

// InsertRecordsOptionKeys holds the names and values of the /insert/records
// options the BulkInserter's setters write.
var InsertRecordsOptionKeys = struct {
	// UpdateOnExistingPK specifies the record collision policy for inserting into a table with a primary key.
	// If set to "true", any existing table record with primary key values that match those
	// of a record being inserted will be replaced by that new record.
	UpdateOnExistingPK string
	// IgnoreExistingPK specifies the record collision error-suppression policy for inserting into a table
	// with a primary key, only used when not in upsert mode (UpdateOnExistingPK is "false").
	IgnoreExistingPK string
	// ReturnIndividualErrors if set to "true", success will always be returned, and any errors found
	// will be included in the info map in the response.
	ReturnIndividualErrors string
	// AllowPartialBatch if set to "true", the insertion of records will be allowed to complete even if some
	// records have errors. Otherwise, the entire batch will fail if any records have errors.
	AllowPartialBatch string
	// TruncateStrings if set to "true", records being inserted will be truncated to fit into the target table.
	TruncateStrings string
	// ErrorHandling decides, when given, whether a batch stops at its first
	// bad record ("abort"); it overrides AllowPartialBatch.
	ErrorHandling string
	// True is the value constant for boolean true in options
	True string
	// False is the value constant for boolean false in options
	False string
}{
	UpdateOnExistingPK:     "update_on_existing_pk",
	IgnoreExistingPK:       "ignore_existing_pk",
	ReturnIndividualErrors: "return_individual_errors",
	AllowPartialBatch:      "allow_partial_batch",
	TruncateStrings:        "truncate_strings",
	ErrorHandling:          "error_handling",
	True:                   "true",
	False:                  "false",
}

// ============================================================================
// FlushOptions
// ============================================================================

// FlushOptions set the BulkInserter's timed flush.
//
// A run sends only the stripes that have reached the batch size when
// FlushWhenFull is set (the default), and every buffered record otherwise.
// Since the insert methods already send a stripe the moment it fills, a timed
// flush with FlushWhenFull set usually finds nothing to send; set it to false
// for the timer to push partial batches out.
//
// An inserter holds the FlushOptions it is given, and GetTimedFlushOptions
// returns them: a change made later through the setters takes effect,
// FlushWhenFull at the next timed flush run, and FlushInterval when
// SetTimedFlushOptions next schedules the timed flush. The setters and
// getters are safe for concurrent use; write the fields directly only before
// handing the options over.
type FlushOptions struct {
	// FlushInterval is the time between runs, in seconds; 0 or less turns
	// the timed flush off. NoPeriodicFlush (-1) is the default.
	FlushInterval int32
	// FlushWhenFull is what a run sends: only full stripes, or, if false,
	// every buffered record.
	FlushWhenFull bool
}

// flushOptionsMu guards the fields of every FlushOptions for its setters
// and getters, so that a change made while an inserter holds the options is
// safe, and FlushOptions stays a plain value.
var flushOptionsMu sync.Mutex

const (
	// NoPeriodicFlush is the flush interval that turns the timed flush off
	// (-1).
	NoPeriodicFlush int32 = -1
	// FlushWhenFullDefault is the default of FlushOptions.FlushWhenFull.
	FlushWhenFullDefault = true
)

// NewDefaultFlushOptions returns the default flush options, with no timed
// flush.
func NewDefaultFlushOptions() *FlushOptions {
	return &FlushOptions{FlushInterval: NoPeriodicFlush, FlushWhenFull: FlushWhenFullDefault}
}

// NewFlushOptions returns flush options with the given values, a negative
// interval taken as NoPeriodicFlush.
func NewFlushOptions(flushWhenFull bool, flushInterval int32) *FlushOptions {
	if flushInterval < 0 {
		flushInterval = NoPeriodicFlush
	}
	return &FlushOptions{FlushInterval: flushInterval, FlushWhenFull: flushWhenFull}
}

// IsFlushWhenFull reports whether a timed flush sends only full stripes.
func (o *FlushOptions) IsFlushWhenFull() bool {
	flushOptionsMu.Lock()
	defer flushOptionsMu.Unlock()
	return o.FlushWhenFull
}

// SetFlushWhenFull sets whether a timed flush sends only full stripes. An
// inserter holding the options sends what it says from its next timed flush
// run.
func (o *FlushOptions) SetFlushWhenFull(flushWhenFull bool) *FlushOptions {
	flushOptionsMu.Lock()
	defer flushOptionsMu.Unlock()
	o.FlushWhenFull = flushWhenFull
	return o
}

// GetFlushInterval returns the interval between timed flushes, in seconds.
func (o *FlushOptions) GetFlushInterval() int32 {
	flushOptionsMu.Lock()
	defer flushOptionsMu.Unlock()
	return o.FlushInterval
}

// SetFlushInterval sets the interval between timed flushes, in seconds,
// keeping the value as given. An inserter holding the options takes it up
// when SetTimedFlushOptions next schedules the timed flush.
func (o *FlushOptions) SetFlushInterval(flushInterval int32) *FlushOptions {
	flushOptionsMu.Lock()
	defer flushOptionsMu.Unlock()
	o.FlushInterval = flushInterval
	return o
}

// ============================================================================
// BulkInserterOptions
// ============================================================================

// DefaultInsertionRetryCount is the default number of times a batch is re-sent
// to the same server, in place of the connection's DefaultMaxRetries.
const DefaultInsertionRetryCount = 7

// DefaultMaxInFlightBatches is the default number of in-flight permits.
const DefaultMaxInFlightBatches = 100

// BulkInserterOptions configures a BulkInserter.
//
// Build them with NewBulkInserterOptions and its setters, or as a literal: a
// literal's MaxInFlightBatches of 0 means DefaultMaxInFlightBatches, and its
// MaxRetries is taken as written, so 0 means one attempt.
type BulkInserterOptions struct {
	// InsertOptions are the /insert/records options sent with every batch;
	// see InsertRecordsOptionKeys.
	InsertOptions map[string]string
	// FlushOptions set the timed flush; nil means the defaults (none).
	FlushOptions *FlushOptions
	// MaxRetries is how many times a batch is re-sent to the same server after
	// its first attempt: its budget, in place of the connection's, counting
	// every re-send. 0 means one attempt. Default DefaultInsertionRetryCount.
	// It must not be negative. What is re-sent follows the request retry
	// rules; a batch into a table with a primary key is re-sent even after a
	// failure that leaves its first copy's outcome unknown, as the server
	// skips a record whose key is already stored.
	MaxRetries int
	// WorkerList gives the worker ranks to send to. nil (the default) takes
	// the connection's ranks and follows its failovers; NewWorkerListEmpty
	// sends everything to the head node for the inserter's life.
	WorkerList *WorkerList
	// MaxInFlightBatches is the number of in-flight permits: how many
	// batches InsertWithBackpressure lets be in flight before it waits. The
	// other insert methods take a permit when one is free and send either
	// way. Default DefaultMaxInFlightBatches; at least 1.
	MaxInFlightBatches int
	// BatchListener, if set, is told of every batch once it has succeeded or
	// finally failed.
	BatchListener BatchInsertionListener
	// RecordType is the type of the records inserted; nil (the default)
	// takes the table's. Its base definition is sent as request_schema_str
	// (from server 7.2.3.18), replacing one given in InsertOptions, maps and
	// structs are written in its columns, and its shard key, or else its
	// primary key, routes them. A type that leaves out columns with defaults
	// has the server fill them in. A JSON inserter ignores it.
	RecordType *Type
	// ParallelSendsPerRank turns off the ordering of batches that share a key.
	// By default (false), on a table with a primary key, a batch is not sent
	// until every batch cut before it that holds one of its keys is done,
	// whichever rank either goes to, so that a later batch's record of a key
	// never lands before an earlier batch's: an upsert of a key then applies
	// after one of the same key in an earlier batch. Batches that share no
	// key are sent at once, and a table without a primary key has no order
	// kept. A JSON inserter reads no keys: where every record goes to one
	// queue, the head node's or a lone worker rank's, its batches are sent
	// one at a time in the order they were cut, and so keep that order too;
	// with several worker ranks its records go to ranks picked at random,
	// and no order is kept. With
	// ParallelSendsPerRank set, every batch is sent at once, up to as many as
	// there are flush workers, and batches sharing a key can then apply out
	// of order.
	ParallelSendsPerRank bool
}

// NewBulkInserterOptions returns the default options.
func NewBulkInserterOptions() *BulkInserterOptions {
	return &BulkInserterOptions{
		FlushOptions:       NewDefaultFlushOptions(),
		MaxRetries:         DefaultInsertionRetryCount,
		MaxInFlightBatches: DefaultMaxInFlightBatches,
	}
}

// setBoolOption writes value as "true" or "false".
func (o *BulkInserterOptions) setBoolOption(key string, value bool) *BulkInserterOptions {
	if value {
		return o.SetOption(key, InsertRecordsOptionKeys.True)
	}
	return o.SetOption(key, InsertRecordsOptionKeys.False)
}

// SetUpdateOnExistingPK sets update_on_existing_pk: whether a record replaces
// the one with the same primary key. It also has the constructor check for
// update permission.
func (o *BulkInserterOptions) SetUpdateOnExistingPK(value bool) *BulkInserterOptions {
	return o.setBoolOption(InsertRecordsOptionKeys.UpdateOnExistingPK, value)
}

// SetIgnoreExistingPK sets ignore_existing_pk: whether a record whose
// primary key exists is dropped without an error.
func (o *BulkInserterOptions) SetIgnoreExistingPK(value bool) *BulkInserterOptions {
	return o.setBoolOption(InsertRecordsOptionKeys.IgnoreExistingPK, value)
}

// SetReturnIndividualErrors sets return_individual_errors: whether the
// server reports bad records one by one.
func (o *BulkInserterOptions) SetReturnIndividualErrors(value bool) *BulkInserterOptions {
	return o.setBoolOption(InsertRecordsOptionKeys.ReturnIndividualErrors, value)
}

// SetAllowPartialBatch sets allow_partial_batch: whether the good records of
// a batch go in when others are bad.
func (o *BulkInserterOptions) SetAllowPartialBatch(value bool) *BulkInserterOptions {
	return o.setBoolOption(InsertRecordsOptionKeys.AllowPartialBatch, value)
}

// SetTruncateStrings sets truncate_strings: whether strings too long for
// their column are cut to fit.
func (o *BulkInserterOptions) SetTruncateStrings(value bool) *BulkInserterOptions {
	return o.setBoolOption(InsertRecordsOptionKeys.TruncateStrings, value)
}

// SetFlushOptions sets the timed flush options.
func (o *BulkInserterOptions) SetFlushOptions(flushOptions *FlushOptions) *BulkInserterOptions {
	o.FlushOptions = flushOptions
	return o
}

// SetMaxRetries sets how many times a batch is re-sent to the same server
// (see MaxRetries). A negative value fails the constructor.
func (o *BulkInserterOptions) SetMaxRetries(maxRetries int) *BulkInserterOptions {
	o.MaxRetries = maxRetries
	return o
}

// SetWorkerList sets the worker ranks to send to; see
// BulkInserterOptions.WorkerList.
func (o *BulkInserterOptions) SetWorkerList(workerList *WorkerList) *BulkInserterOptions {
	o.WorkerList = workerList
	return o
}

// SetOption sets any /insert/records option.
func (o *BulkInserterOptions) SetOption(key, value string) *BulkInserterOptions {
	if o.InsertOptions == nil {
		o.InsertOptions = make(map[string]string)
	}
	o.InsertOptions[key] = value
	return o
}

// SetMaxInFlightBatches sets the number of in-flight permits, at least 1.
func (o *BulkInserterOptions) SetMaxInFlightBatches(maxBatches int) *BulkInserterOptions {
	o.MaxInFlightBatches = max(maxBatches, 1)
	return o
}

// SetBatchListener sets the listener told of every batch.
func (o *BulkInserterOptions) SetBatchListener(listener BatchInsertionListener) *BulkInserterOptions {
	o.BatchListener = listener
	return o
}

// SetRecordType sets the type of the records inserted; see
// BulkInserterOptions.RecordType.
func (o *BulkInserterOptions) SetRecordType(recordType *Type) *BulkInserterOptions {
	o.RecordType = recordType
	return o
}

// SetParallelSendsPerRank sets whether batches sharing a key may be sent at
// once, out of order; see BulkInserterOptions.ParallelSendsPerRank.
func (o *BulkInserterOptions) SetParallelSendsPerRank(parallel bool) *BulkInserterOptions {
	o.ParallelSendsPerRank = parallel
	return o
}

// requiresIndividualErrorHandling reports whether the inserter emulates the
// server stopping at the first bad record.
//
// It needs return_individual_errors to be "true", so that the server reports
// bad records one by one. Then, if error_handling is given, it must be
// "abort"; otherwise allow_partial_batch must not be "true". The "true"
// values are matched exactly, and "abort" ignoring case.
func (o *BulkInserterOptions) requiresIndividualErrorHandling() bool {
	opts := o.InsertOptions
	if opts[InsertRecordsOptionKeys.ReturnIndividualErrors] != InsertRecordsOptionKeys.True {
		return false
	}
	if errorHandling := opts[InsertRecordsOptionKeys.ErrorHandling]; errorHandling != "" {
		return strings.EqualFold(errorHandling, "abort")
	}
	return opts[InsertRecordsOptionKeys.AllowPartialBatch] != InsertRecordsOptionKeys.True
}

// ============================================================================
// Results, errors and metrics
// ============================================================================

// BatchInsertionResult describes a batch once it has succeeded or finally
// failed, for a BatchInsertionListener.
type BatchInsertionResult struct {
	// WorkerURL is the URL the batch was sent to, /insert/records included.
	WorkerURL string
	// BatchSize is the number of records in the batch.
	BatchSize int
	// CountInserted and CountUpdated are what the server reported.
	CountInserted int64
	CountUpdated  int64
	// Success reports whether the server took the batch.
	Success bool
	// ErrorMessage is why the batch failed, or "".
	ErrorMessage string
	// EncodeTime is the time taken to build the request: encoding the
	// records, and compressing them if Snappy applies.
	EncodeTime time.Duration
	// NetworkTime is the time taken sending it, retries included.
	NetworkTime time.Duration
	// TotalTime is the batch's whole time.
	TotalTime time.Duration
	// Attempt is the attempt that ended the batch, 0 for the first.
	Attempt int
}

// BatchInsertionListener is told of every batch once it has succeeded or
// finally failed. It is called on the flush worker that sent the batch, so it
// must be quick and safe for concurrent use. A batch whose records were
// re-routed, after a failover or because it was routed for a cluster since
// left, is not reported; the batches they went out in are.
type BatchInsertionListener interface {
	// OnBatchInserted is called once per batch.
	OnBatchInserted(result *BatchInsertionResult)
}

// BatchListenerFunc adapts a function to a BatchInsertionListener.
type BatchListenerFunc func(result *BatchInsertionResult)

// OnBatchInserted calls f.
func (f BatchListenerFunc) OnBatchInserted(result *BatchInsertionResult) { f(result) }

// InsertError is a failure the error queue holds: a batch that failed, or a
// record of one the server refused.
type InsertError struct {
	// URL is the head node URL of the cluster the records were sent to, or
	// "" for records that could not be routed or were not sent.
	URL string
	// WorkerURL is the URL the records were sent to, /insert/records
	// included, or the table's name for a buffered record that could not be
	// routed again after a failover.
	WorkerURL string
	// Records are the records that failed: the batch's, or the one record
	// of a record error. A failed refresh of the shard mapping has none.
	Records []any
	// RecordCount is the number of records that failed, len(Records).
	RecordCount int
	// Message is the failure, without a kind before it.
	Message string
	// Timestamp is when it was queued.
	Timestamp time.Time
	// Cause is the error underneath, if any, so that errors.Is(err,
	// KindExit) and the like work through Unwrap.
	Cause error
}

// Error describes the failure in the form
// "InsertError at <url>: <message> (<n> records)".
func (e *InsertError) Error() string {
	return fmt.Sprintf("InsertError at %s: %s (%d records)", e.WorkerURL, e.Message, e.RecordCount)
}

// Unwrap returns the cause.
func (e *InsertError) Unwrap() error { return e.Cause }

// InsertWarning is a warning the warning queue holds: one the server gave
// with a batch it took, or the note that records of a batch may already have
// been stored.
type InsertWarning struct {
	// URL is the head node URL of the cluster the batch was sent to, or ""
	// for none.
	URL string
	// Message is the warning.
	Message string
	// Records are the records that may already have been stored, for a
	// batch re-sent after a failure that leaves an earlier copy's outcome
	// unknown and then meeting primary key collisions: the one record the
	// server named, or the batch's where it named none. nil for any other
	// warning.
	Records []any
}

// String returns the warning's message.
func (w InsertWarning) String() string { return w.Message }

// InsertErrors is the error a BulkInserter returns to its caller for failed
// batches and unroutable records: Flush, FlushContext, Close, CloseContext
// and CloseWithTimeout return one for the batches that failed since the
// previous flush, and the insert methods for a record they cannot route.
//
// It holds every failure since the previous flush, in Errors, and takes its
// message and URL from the first. Record errors, which are only queued, are
// not among them. Every failure is also in the error queue, whether or not
// an InsertErrors reported it: see DrainErrors.
type InsertErrors struct {
	// URL is the head node URL of the cluster the records were sent to, or
	// "" for records that could not be routed or were not sent.
	URL string
	// Records are the records that failed, those of each failure in turn.
	Records []any
	// Message is the first failure's message.
	Message string
	// Errors are the failures, in the order they were queued.
	Errors []InsertError
}

// Error returns Message, followed by the number of further failures if there
// are any: "<message> (and <n> more failure(s))".
func (e *InsertErrors) Error() string {
	if len(e.Errors) > 1 {
		return fmt.Sprintf("%s (and %d more failure(s))", e.Message, len(e.Errors)-1)
	}
	return e.Message
}

// Unwrap returns the failures, so that errors.Is, errors.As and KindOf look
// through them, the first first.
func (e *InsertErrors) Unwrap() []error {
	errs := make([]error, len(e.Errors))
	for i := range e.Errors {
		errs[i] = &e.Errors[i]
	}
	return errs
}

// newInsertErrors returns the InsertErrors of failures, nil for none.
func newInsertErrors(failures []InsertError) *InsertErrors {
	if len(failures) == 0 {
		return nil
	}
	e := &InsertErrors{URL: failures[0].URL, Message: failures[0].Message, Errors: failures}
	for i := range failures {
		e.Records = append(e.Records, failures[i].Records...)
	}
	return e
}

// FailedBatch is a failure handed to the DLQ, with the records that failed.
//
// Deprecated: the DLQ drops failures it has no room for. Use DrainErrors,
// which keeps every one.
type FailedBatch struct {
	// URL is the URL the records were sent to.
	URL string
	// Records are the records that failed.
	Records []any
	// Err is the failure, an *InsertError.
	Err error
}

// dlqCapacity is how many failures the DLQ holds unread before it drops
// them.
const dlqCapacity = 100

// BackpressureMetrics describe the in-flight permits and the batches queued
// or being sent.
type BackpressureMetrics struct {
	// MaxInFlightBatches is the number of permits.
	MaxInFlightBatches int
	// AvailablePermits is the number free now.
	AvailablePermits int
	// InFlightBatches is the number of batches queued or being sent,
	// including those sent without a permit.
	InFlightBatches int
	// PendingBatches is the same count, as GetPendingBatches gives it.
	PendingBatches int64
	// UtilizationPct is InFlightBatches as a percentage of
	// MaxInFlightBatches; above 100 when the non-blocking paths send without
	// permits.
	UtilizationPct float64
}

// ============================================================================
// BulkInserter
// ============================================================================

// BulkInserter inserts records in batches, each sent straight to the worker
// rank that owns its records' shard.
//
// Insert, InsertStruct, InsertWithShardKey, InsertWithBackpressure and
// InsertBatch route each record and buffer it; a stripe of a rank's queue
// that reaches the batch size is handed to the flush workers. They encode the
// batch, send it to its rank and retry it; what fails then goes to the error
// queue (DrainErrors), since no caller is waiting.
// Flush sends what is buffered and waits for the batches handed over before
// it; Close also stops the workers.
//
// It takes records of any of these kinds:
//
//   - map[string]any, a column's value by its name;
//   - *GenericRecord;
//   - a struct, or a pointer to one, whose fields are columns as
//     NewTypeFromStruct describes, read by reflection once per type;
//   - any of these that also implements ShardKeyExtractor, which then gives
//     its shard key values;
//   - for an inserter made by NewBulkInserterJSON, JSON objects as string,
//     []byte or json.RawMessage.
//
// Records are written in the table's column order, each column's value
// converted to its column's Avro type as a GenericRecord's is; a
// *GenericRecord is written by its own type. A record that does
// not encode is sent empty in its place, and the server reports it.
//
// A BulkInserter is safe for concurrent use; share it by its pointer, never
// by a copy. Close it when done: an inserter dropped without Close loses
// what it buffered and queued, with a warning.
type BulkInserter struct {
	*bulkInserter
	noCopy noCopy
}

// bulkInserter is the BulkInserter's state. The flush workers and the timed
// flush hold it, not the BulkInserter, so that a BulkInserter nobody holds
// can be collected, and its workers stopped.
type bulkInserter struct {
	kinetica  *Kinetica
	tableName string
	batchSize int
	// options are the insert options sent with every batch,
	// request_schema_str included; not changed after construction.
	options           map[string]string
	isTableReplicated bool
	// numStripes is the number of stripes of each worker queue: one when the
	// order of the batches sharing a key is kept, and otherwise GOMAXPROCS,
	// but for the lone queue of a JSON inserter keeping the order (see
	// newQueues).
	numStripes int

	// recordType is the type records are written in, and what the key
	// builder reads keys by: the options' RecordType, or else the table's.
	// nil for a JSON inserter.
	recordType *Type
	keyBuilder *RecordKeyBuilder
	hasKey     bool
	// json reports a JSON inserter; jsonOptions are its options.
	json        bool
	jsonOptions atomic.Pointer[JSONOptions]
	// requestHead and requestTail are the /insert/records body before and
	// after its records, which are written between them.
	requestHead, requestTail []byte
	// recordSizeHint is the mean size of an encoded record of the last
	// batch, to size the next body.
	recordSizeHint atomic.Int64
	// structLayouts holds a *structLayout per struct record type.
	structLayouts sync.Map

	routing atomic.Pointer[routingState]

	jobs *jobQueue
	// parallelSendsPerRank is the option: whether batches sharing a key may
	// be sent at once.
	parallelSendsPerRank bool
	// primaryKeyTable reports a table with a primary key, whose batches
	// sharing a key must reach the server in order.
	primaryKeyTable bool
	// ordered reports that batches sharing a key are sent in order: a table
	// with a primary key, and the option not turned off. A JSON inserter,
	// whose records' keys are not read, keeps the order of the batches of a
	// sole queue instead (see jobQueue).
	ordered   bool
	workersWG sync.WaitGroup
	// submitBatch sends one batch; tests replace it to run without a server.
	submitBatch func(ctx context.Context, url string, req *batchRequest, recordCount int) (batchOutcome, error)
	batchPool   sync.Pool

	maxRetries             atomic.Int64
	returnIndividualErrors bool
	simulateErrorMode      atomic.Bool

	countInserted  atomic.Int64
	countUpdated   atomic.Int64
	pendingBatches atomic.Int64
	flushes        *flushTracker

	// permits holds a token per in-flight permit taken.
	permits            chan struct{}
	maxInFlightBatches int
	listener           BatchInsertionListener

	errMu sync.Mutex
	errs  []InsertError
	// failures are the failures an InsertErrors reports, queued since the
	// last flush took them for its InsertErrors.
	failures []InsertError
	warnings []InsertWarning
	dlqMu    sync.Mutex
	dlq      chan FailedBatch
	dlqOpen  bool

	timedMu sync.Mutex
	// flushOptions are the timed flush options given, held, not copied, so
	// that a change made through them takes effect.
	flushOptions *FlushOptions
	timedStop    chan struct{}
	timedRunning atomic.Bool
	// timedRunMu is held by a timed flush run, and by the shutdown, which so
	// waits for a run under way.
	timedRunMu sync.Mutex

	// closing is set when a close begins: records, flushes and changes of
	// the timed flush options are refused from then on. Producers read it
	// under their stripe's lock (see stopAccepting).
	closing atomic.Bool
	// closed is set when the workers are told to stop; dispatch refuses
	// batches from then on.
	closed       atomic.Bool
	done         chan struct{}
	shutdownOnce sync.Once

	// monitor serializes failovers, shard mapping updates and rebuilds. The
	// fields after it are guarded by it.
	monitor      sync.Mutex
	workerList   *WorkerList
	lastSnapshot *multiHeadState

	shardVersion    atomic.Int64
	shardUpdateTime atomic.Int64
	// currentHeadURL is the head node URL of the cluster the queues were
	// last built for; nil for none.
	currentHeadURL atomic.Pointer[url.URL]
	// rebuildOwed is set by an update that found the connection moving
	// under it, and so published nothing, or by a construction that could
	// not fetch the shard mapping, and cleared by the next update to
	// publish: until then each batch, and each record the routing state
	// cannot place, rebuilds first. Written under the monitor once the
	// inserter is built.
	rebuildOwed atomic.Bool
}

// NewBulkInserter returns a BulkInserter with default options but for the
// given flush workers, timed flush and insert options.
//
// flushInterval, if positive, flushes every buffered record that often, in
// whole seconds (FlushOptions with FlushWhenFull false), as the timer always
// did here; a sub-second interval turns it off.
//
// Deprecated: use NewBulkInserterWithOptions or NewBulkInserterContext.
func NewBulkInserter(db *Kinetica, tableName string, batchSize int, maxConcurrentFlushes int, flushInterval time.Duration,
	opts *InsertRecordsOptions) (*BulkInserter, error) {
	options := NewBulkInserterOptions()
	if opts != nil {
		options.InsertOptions = opts.ToMap()
	}
	if flushInterval > 0 {
		options.FlushOptions = NewFlushOptions(false, int32(flushInterval/time.Second))
	}
	return NewBulkInserterContext(context.Background(), db, tableName, batchSize, maxConcurrentFlushes, options)
}

// NewBulkInserterWithOptions returns a BulkInserter of tableName; see
// NewBulkInserterContext.
func NewBulkInserterWithOptions(db *Kinetica, tableName string, batchSize int, numWorkers int,
	options *BulkInserterOptions) (*BulkInserter, error) {
	return NewBulkInserterContext(context.Background(), db, tableName, batchSize, numWorkers, options)
}

// NewBulkInserterContext returns a BulkInserter of tableName ([schema.]table)
// with the given options, nil for the defaults.
//
// batchSize is the number of records per batch, at least 1. numWorkers is
// the number of flush workers, that is, of batches sent at once; 0 (or less)
// starts one per CPU.
//
// It fails if the user lacks insert permission on the table, or update
// permission when update_on_existing_pk is set ("User <name> doesn't have
// requisite permissions on the table <t> to use BulkInserter"), if the batch
// size is below 1 ("Batch size must be greater than zero."), or if the
// server refuses to describe the table ("Table '<t>' does not exist or cannot
// be used: <the server's message>", a KindConfig error wrapping the
// server's). A server that cannot be reached or is shutting down fails it
// with that error itself, of its own kind (KindConnection, KindExit, ...),
// not as a table that does not exist. ctx bounds the requests it sends.
func NewBulkInserterContext(ctx context.Context, db *Kinetica, tableName string, batchSize int, numWorkers int,
	options *BulkInserterOptions) (*BulkInserter, error) {
	return newBulkInserter(ctx, db, tableName, batchSize, numWorkers, options, nil)
}

// NewBulkInserterJSON returns a BulkInserter of JSON records: each record is
// one JSON object, as a string, []byte or json.RawMessage, which the client
// does not read. Each goes to the rank of a random shard, and a batch is sent
// as one JSON array to the rank's /insert/records/json. With
// JSONOptions.IsValidateJSON, each record inserted must be a JSON object as
// IsValidJSON takes one. The other parameters are as for
// NewBulkInserterContext.
func NewBulkInserterJSON(ctx context.Context, db *Kinetica, tableName string, batchSize int, numWorkers int,
	options *BulkInserterOptions, jsonOptions JSONOptions) (*BulkInserter, error) {
	return newBulkInserter(ctx, db, tableName, batchSize, numWorkers, options, &jsonOptions)
}

// requestSchemaVersion is the first server version that takes a batch's
// request_schema_str.
var requestSchemaVersion = NewKineticaVersion(7, 2, 3, 18)

// newBulkInserter makes every BulkInserter: a JSON inserter when jsonOptions
// is not nil.
func newBulkInserter(ctx context.Context, db *Kinetica, tableName string, batchSize, numWorkers int,
	options *BulkInserterOptions, jsonOptions *JSONOptions) (*BulkInserter, error) {
	log := db.Logger().Sugar()
	log.Debugf("Creating BulkInserter for table '%s' with batch_size=%d, num_workers=%d", tableName, batchSize, numWorkers)
	if options == nil {
		options = NewBulkInserterOptions()
	}
	if options.MaxRetries < 0 {
		return nil, NewError(KindConfig, "Max retries must not be negative.")
	}
	insertOptions := maps.Clone(options.InsertOptions)

	log.Debugf("Checking permissions for table '%s'", tableName)
	if err := checkBulkInserterPermissions(ctx, db, tableName, insertOptions); err != nil {
		return nil, err
	}

	if batchSize < 1 {
		return nil, NewError(KindConfig, "Batch size must be greater than zero.")
	}

	showTable, err := db.ShowTable(withOwnRead(ctx), &ShowTableRequest{TableName: tableName, Options: map[string]string{}})
	if err != nil {
		return nil, describeTableError(tableName, err)
	}
	isTableReplicated := len(showTable.TableDescriptions) > 0 &&
		slicesContains(showTable.TableDescriptions[0], "REPLICATED")
	log.Debugf("Table '%s' is_replicated=%t", tableName, isTableReplicated)
	primaryKeyTable := tableHasPrimaryKey(showTable)

	// The record type: the one given, or else the table's. Its base
	// definition is the request_schema_str, replacing any the caller set. A
	// JSON inserter has no record type, and sends no request_schema_str.
	var recordType *Type
	if jsonOptions == nil {
		if recordType = options.RecordType; recordType == nil {
			if recordType, err = NewTypeFromTableResponse(tableName, showTable); err != nil {
				return nil, err
			}
		}
		if version := db.GetServerVersion(); version != nil && !requestSchemaVersion.IsNewerThan(*version) {
			if insertOptions == nil {
				insertOptions = map[string]string{}
			}
			insertOptions["request_schema_str"] = recordType.BaseDefinition()
		}
	}

	// A list given is honoured as it is; otherwise the rank addresses the
	// connection resolved for its current cluster, the one the queues are
	// built for. They are acquired, not read as held: the first inserter
	// built after connecting, or after a failover, then waits for the
	// arrival's probe, and does not start on addresses nothing has verified
	// only to rebuild on its first flush.
	cluster := clusterPositionOf(db)
	workers := options.WorkerList
	if workers == nil {
		workers = newWorkerListFromSnapshot(db.acquireMultiHeadState(ctx, false))
	}
	multiHeadEnabled := !workers.IsEmpty()
	useHeadNode := useHeadNodeFor(multiHeadEnabled, isTableReplicated)
	log.Debugf("Multi-head configuration: multi_head_enabled=%t, use_head_node=%t", multiHeadEnabled, useHeadNode)

	// The key builder reads the record type's shard key, or else its primary
	// key; a JSON inserter reads no keys, and has none
	var keyBuilder *RecordKeyBuilder
	if recordType != nil {
		if keyBuilder, err = NewRecordKeyBuilder(recordType); err != nil {
			return nil, err
		}
		if keyBuilder.HasKey() {
			log.Debugf("Shard columns: %v", keyBuilder.ColumnNames())
		}
	}

	bi := &bulkInserter{
		kinetica:               db,
		tableName:              tableName,
		batchSize:              batchSize,
		options:                insertOptions,
		isTableReplicated:      isTableReplicated,
		numStripes:             max(runtime.GOMAXPROCS(0), 1),
		recordType:             recordType,
		keyBuilder:             keyBuilder,
		hasKey:                 keyBuilder != nil && keyBuilder.HasKey(),
		json:                   jsonOptions != nil,
		returnIndividualErrors: options.requiresIndividualErrorHandling(),
		listener:               options.BatchListener,
		workerList:             workers,
		primaryKeyTable:        primaryKeyTable,
	}
	if jsonOptions != nil {
		bi.jsonOptions.Store(jsonOptions)
	}
	if err := bi.initPipeline(options); err != nil {
		return nil, err
	}

	// The queues: the head node's, or one per live worker rank
	var urls []string
	var rankToWorker []int
	if useHeadNode {
		urls, rankToWorker = []string{bi.headNodeURL()}, []int{0, -1, -1}
	} else {
		urls, rankToWorker = mapRanksToWorkers(workers.URLs)
	}
	log.Debugf("Configured %d worker URLs", len(urls))
	routing := newRoutingState(multiHeadEnabled, isTableReplicated, bi.newQueues(len(urls)), nil, rankToWorker,
		insertURLsOf(urls), 0)
	routing.cluster = cluster
	bi.routing.Store(routing)
	bi.lastSnapshot = db.currentMultiHeadState()
	bi.setCurrentHeadURL(db.getURL())

	// The shard mapping. A connection failure leaves the inserter without
	// one, to refuse records until a later update fetches it, which the next
	// record refused for want of it, or the next batch, makes; any other
	// failure fails the constructor.
	if !useHeadNode {
		if err := bi.fetchInitialShardMapping(ctx); err != nil {
			return nil, err
		}
	}

	numFlushWorkers := flushWorkerCount(numWorkers, runtime.NumCPU())
	log.Debugf("Starting %d flush workers (requested=%d, stripes=%d)", numFlushWorkers, numWorkers, bi.numStripes)
	bi.startWorkers(numFlushWorkers)
	bi.startTimedFlush(false)

	log.Debugf("BulkInserter ready for table '%s': %d workers, batch_size=%d, multi_head=%t, max_in_flight=%d",
		tableName, len(urls), batchSize, multiHeadEnabled, bi.maxInFlightBatches)
	return newBulkInserterHandle(bi), nil
}

// initPipeline sets up what the pipeline needs from the options: the job
// queue and the order it keeps, the stripes of the queues, the permits, the
// DLQ, the retries, the flush options, the batch pool and the frame of the
// /insert/records body. The table, its type and key builder must be set, and
// the queues are built after it.
func (bi *bulkInserter) initPipeline(options *BulkInserterOptions) error {
	bi.parallelSendsPerRank = options.ParallelSendsPerRank
	bi.ordered = bi.primaryKeyTable && !options.ParallelSendsPerRank
	// A rank's records are kept in one stripe when the order is kept (see
	// rankQueue.lock); a JSON inserter's only where there is one queue (see
	// newQueues)
	if bi.ordered && !bi.json {
		bi.numStripes = 1
	}
	bi.jobs = newJobQueue(bi.ordered)
	bi.jobs.keyless = bi.json
	bi.flushes = newFlushTracker()
	bi.dlq = make(chan FailedBatch, dlqCapacity)
	bi.dlqOpen = true
	bi.done = make(chan struct{})
	bi.submitBatch = bi.submitBatchToURL
	bi.maxRetries.Store(int64(options.MaxRetries))
	bi.maxInFlightBatches = options.MaxInFlightBatches
	if bi.maxInFlightBatches == 0 {
		bi.maxInFlightBatches = DefaultMaxInFlightBatches
	}
	bi.maxInFlightBatches = max(bi.maxInFlightBatches, 1)
	bi.permits = make(chan struct{}, bi.maxInFlightBatches)
	// Held, not copied, so that a change made through them takes effect
	if bi.flushOptions = options.FlushOptions; bi.flushOptions == nil {
		bi.flushOptions = NewDefaultFlushOptions()
	}
	batchSize := bi.batchSize
	bi.batchPool.New = func() any {
		batch := make([]queuedRecord, 0, batchSize)
		return &batch
	}
	if !bi.json {
		var err error
		if bi.requestHead, bi.requestTail, err = encodeInsertRequestFrame(bi.tableName, bi.options); err != nil {
			return err
		}
	}
	return nil
}

// newBulkInserterHandle returns the handle callers hold. Once nobody holds
// it, its workers are stopped, with a warning about anything left unsent.
func newBulkInserterHandle(bi *bulkInserter) *BulkInserter {
	handle := &BulkInserter{bulkInserter: bi}
	runtime.SetFinalizer(handle, func(h *BulkInserter) { h.bulkInserter.abandon() })
	return handle
}

// noCopy makes go vet report a copied BulkInserter: the copy would not keep
// the original alive, and the original's workers would be stopped once
// nobody held it.
type noCopy struct{}

// Lock is for go vet's copylocks check.
func (*noCopy) Lock() {}

// Unlock is for go vet's copylocks check.
func (*noCopy) Unlock() {}

// checkBulkInserterPermissions checks the user's permissions on the table:
// insert, and update too when update_on_existing_pk is "true" in any case. A
// failed check is refused with a KindConfig error; a request that fails,
// with its error.
func checkBulkInserterPermissions(ctx context.Context, db *Kinetica, tableName string, insertOptions map[string]string) error {
	has := func(permission string) (bool, error) {
		resp, err := db.HasPermission(ctx, &HasPermissionRequest{
			Principal:  "",
			Object:     tableName,
			ObjectType: "table",
			Permission: permission,
			Options:    map[string]string{},
		})
		if err != nil {
			return false, err
		}
		return resp.HasPermission, nil
	}
	insertOK, err := has("insert")
	if err != nil {
		return err
	}
	updateOK := true
	if strings.EqualFold(insertOptions[InsertRecordsOptionKeys.UpdateOnExistingPK], InsertRecordsOptionKeys.True) {
		if updateOK, err = has("update"); err != nil {
			return err
		}
	}
	if !insertOK || !updateOK {
		// The username, null when none was given
		username := db.GetUsername()
		if username == "" {
			username = "null"
		}
		return NewError(KindConfig, fmt.Sprintf("User %s doesn't have requisite permissions on the table %s to use BulkInserter",
			username, tableName))
	}
	return nil
}

// describeTableError is the error of a constructor whose /show/table request
// failed with err. A request the server answered by refusing it, with an
// error reply or as unauthorized, means the table cannot be used: a KindConfig
// error that keeps the server's message and wraps err. Any other failure, a
// server that is exiting or cannot be reached, a response that broke off, a
// context that ended, says nothing about the table, and is returned as it
// is, so that the caller can tell an outage from a table that is not there.
func describeTableError(tableName string, err error) error {
	switch KindOf(err) {
	case KindAPI, KindUnauthorized:
		return newErrorWithCause(KindConfig, fmt.Sprintf("Table '%s' does not exist or cannot be used: %s", tableName,
			ErrorMessage(err)), err)
	}
	return err
}

// tableHasPrimaryKey reports whether the table /show/table describes has a
// primary key: whether two records of one key replace or refuse one
// another, which makes the order of the batches holding them matter.
func tableHasPrimaryKey(showTable *ShowTableResponse) bool {
	if len(showTable.Properties) == 0 {
		return false
	}
	for _, properties := range showTable.Properties[0] {
		if slicesContains(properties, "primary_key") {
			return true
		}
	}
	return false
}

// flushWorkerCount is the number of flush workers to start for a requested
// count: one per CPU for 0 (or less), and the count asked for otherwise.
func flushWorkerCount(requested, cpus int) int {
	if requested <= 0 {
		return max(cpus, 1)
	}
	return requested
}

// slicesContains reports whether list holds s.
func slicesContains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// ============================================================================
// Inserting
// ============================================================================

// Insert routes record and buffers it; once its stripe holds a batch, the
// batch is handed to the flush workers, with an in-flight permit if one is
// free and without one otherwise.
//
// It fails, queueing nothing, for a record it cannot route ("No shard mapping
// is available for table '<t>'; ...", "Attempted to insert into worker rank
// that has been removed! ...", "Unable to calculate shard/primary key; ...")
// or that a JSON inserter asked to check finds is not a JSON object ("String
// passed in is Not a valid JSON record"). A record it cannot route is
// returned in an *InsertErrors, as InsertBatch returns one: its Records are
// that one record, it has no URL, and its kind and message are the routing
// failure's, which errors.Is and errors.As find through it. Once the inserter
// has been closed
// it fails, queueing nothing ("BulkInserter for table '<t>' is closed; 1
// record(s) were not sent"); see Close. Once a record error has arrived in
// stop-on-error mode (see IsReturnIndividualErrors), records are dropped
// without an error, and so are the batches handed over and not yet sent.
func (bi *BulkInserter) Insert(record any) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.Insert(record)
}

// Insert is BulkInserter.Insert.
func (bi *bulkInserter) Insert(record any) error {
	return bi.insertOne(record, keySource{})
}

// InsertStruct inserts record as Insert does, routed by the shard key values
// of routingMap, a column's value by its name, instead of by its own.
func (bi *BulkInserter) InsertStruct(record any, routingMap map[string]any) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.InsertStruct(record, routingMap)
}

// InsertStruct is BulkInserter.InsertStruct.
func (bi *bulkInserter) InsertStruct(record any, routingMap map[string]any) error {
	if routingMap == nil {
		return bi.insertOne(record, keySource{})
	}
	return bi.insertOne(record, keySource{kind: keyFromMap, values: routingMap})
}

// InsertWithShardKey inserts record as Insert does, routed by the given shard
// key values instead of by its own. A key column the values leave out is
// taken as null.
func (bi *BulkInserter) InsertWithShardKey(record any, shardKeyValues ShardKeyValues) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.InsertWithShardKey(record, shardKeyValues)
}

// InsertWithShardKey is BulkInserter.InsertWithShardKey.
func (bi *bulkInserter) InsertWithShardKey(record any, shardKeyValues ShardKeyValues) error {
	return bi.insertOne(record, keySource{kind: keyFromValues, shardKeyValues: shardKeyValues})
}

// InsertWithBackpressure inserts record as Insert does, but when it fills a
// batch, waits for an in-flight permit before handing the batch over. With
// only this method in use, at most MaxInFlightBatches batches are in flight.
//
// If ctx ends while it waits, the batch is handed over without a permit, so
// no record is lost, and ctx's error is returned: the record was queued.
func (bi *BulkInserter) InsertWithBackpressure(ctx context.Context, record any) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.InsertWithBackpressure(ctx, record)
}

// InsertWithBackpressure is BulkInserter.InsertWithBackpressure.
func (bi *bulkInserter) InsertWithBackpressure(ctx context.Context, record any) error {
	if bi.closing.Load() {
		return bi.closedError(1)
	}
	if err := bi.checkRecord(record); err != nil {
		return err
	}
	if bi.simulateErrorMode.Load() {
		return nil
	}
	// A record that would fill a batch with no permit free is not buffered
	// until one is: the batch is handed over before its stripe is unlocked,
	// and waiting there would hold other producers back
	mode := permitWanted
	var waitErr error
	for {
		done, err := bi.routeAndBuffer(record, keySource{}, mode)
		if err != nil {
			return err
		}
		if done {
			return waitErr
		}
		var permit bool
		if permit, waitErr = bi.acquirePermit(ctx); permit {
			mode = permitHeld
		} else {
			mode = permitNone
		}
	}
}

// InsertBatch routes every record and buffers them, locking each destination
// once, and hands a batch to the flush workers each time a stripe reaches
// the batch size: no batch is larger than the batch size.
//
// The checks are Insert's. A JSON inserter asked to check its records checks
// them all first, and refuses the list with nothing queued: with an
// *InsertErrors whose message is "List passed in is not a list of valid JSON
// strings", with no Records and no URL. A record that cannot be routed
// fails the call, the records before it having been queued: with an
// *InsertErrors whose Records are the records not queued, that one and those
// after it, and whose kind and message are the routing failure's.
//
// Once the inserter has been closed it fails ("BulkInserter for table '<t>'
// is closed; <n> record(s) were not sent"). When a close on another
// goroutine overlaps the call, the records buffered before it are sent by
// the close, and the error counts the rest.
func (bi *BulkInserter) InsertBatch(records []any) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.InsertBatch(records)
}

// InsertBatch is BulkInserter.InsertBatch.
func (bi *bulkInserter) InsertBatch(records []any) error {
	if len(records) == 0 {
		return nil
	}
	if bi.closing.Load() {
		return bi.closedError(len(records))
	}
	if err := bi.checkRecords(len(records), func(i int) any { return records[i] }); err != nil {
		return err
	}
	if bi.simulateErrorMode.Load() {
		return nil
	}
	return bi.queueBatch(len(records), func(i int) any { return records[i] })
}

// InsertBatchOf inserts records of any one Go type as InsertBatch does.
func InsertBatchOf[T any](bi *BulkInserter, records []T) error {
	defer runtime.KeepAlive(bi)
	if len(records) == 0 {
		return nil
	}
	if bi.closing.Load() {
		return bi.closedError(len(records))
	}
	record := func(i int) any { return records[i] }
	if err := bi.checkRecords(len(records), record); err != nil {
		return err
	}
	if bi.simulateErrorMode.Load() {
		return nil
	}
	return bi.queueBatch(len(records), record)
}

// insertOne is Insert, routed by src when it gives the key.
func (bi *bulkInserter) insertOne(record any, src keySource) error {
	// Refused early here, before the record is looked at; what decides for
	// a record racing with a close is the check under its stripe's lock
	if bi.closing.Load() {
		return bi.closedError(1)
	}
	if err := bi.checkRecord(record); err != nil {
		return err
	}
	return bi.queueRecord(record, src)
}

// queueRecord routes a checked record and buffers it, handing its stripe to
// the flush workers once full.
func (bi *bulkInserter) queueRecord(record any, src keySource) error {
	// In stop-on-error mode records are dropped
	if bi.simulateErrorMode.Load() {
		return nil
	}
	_, err := bi.routeAndBuffer(record, src, permitIfFree)
	return err
}

// ============================================================================
// Flushing and closing
// ============================================================================

// Flush hands every buffered record to the flush workers and waits until
// every batch handed over before it returns has been sent, rerouted batches
// included. Afterwards every record queued before the call is in the table
// or in the error queue. It does not wait for the batches other producers
// hand over meanwhile. In stop-on-error mode it discards what is buffered.
//
// It returns an *InsertErrors if batches failed since the previous flush:
// those handed over by the insert methods and the timed flush as well as its
// own. Record errors are not among them; read them with DrainErrors, which
// also holds every failure the InsertErrors reports.
//
// Once the inserter has been closed, Flush, FlushContext, FlushNoWait and
// ForceFlush fail ("BulkInserter for table '<t>' is closed"): the close
// flushes what was buffered.
func (bi *BulkInserter) Flush() error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.Flush()
}

// Flush is BulkInserter.Flush.
func (bi *bulkInserter) Flush() error {
	return bi.FlushContext(context.Background())
}

// FlushContext is Flush, giving up the wait, with ctx's error, when ctx ends;
// the batches are sent all the same, and their failures are left for the
// next flush to return.
func (bi *BulkInserter) FlushContext(ctx context.Context) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.FlushContext(ctx)
}

// FlushContext is BulkInserter.FlushContext.
func (bi *bulkInserter) FlushContext(ctx context.Context) error {
	if bi.closing.Load() {
		return bi.closedError(0)
	}
	if err := bi.flushBuffered(); err != nil {
		return err
	}
	if err := bi.waitForFlushedBatches(ctx, bi.flushes.cut()); err != nil {
		return err
	}
	return bi.takeFailures()
}

// FlushNoWait hands every buffered record to the flush workers without
// waiting for them. A read of the table afterwards may not see them; see
// GetPendingBatches.
func (bi *BulkInserter) FlushNoWait() error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.FlushNoWait()
}

// FlushNoWait is BulkInserter.FlushNoWait.
func (bi *bulkInserter) FlushNoWait() error {
	if bi.closing.Load() {
		return bi.closedError(0)
	}
	return bi.flushBuffered()
}

// flushBuffered is FlushNoWait, whether or not the inserter has been closed:
// the flush of a close, and of the timed flush.
func (bi *bulkInserter) flushBuffered() error {
	bi.logger().Debug("Flushing all buffered records")
	n, err := bi.dispatchBuffered(false)
	bi.logger().Sugar().Debugf("Flushed %d batches to workers", n)
	return err
}

// ForceFlush hands every buffered record to the flush workers without
// waiting.
//
// Deprecated: use FlushNoWait, or Flush to wait for the batches.
func (bi *BulkInserter) ForceFlush() error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.ForceFlush()
}

// ForceFlush is BulkInserter.ForceFlush.
func (bi *bulkInserter) ForceFlush() error {
	return bi.FlushNoWait()
}

// Close flushes every buffered record, waits for every batch with no time
// limit, and stops the flush workers and the timed flush; it then logs a
// summary.
//
// From the moment it is called the inserter accepts nothing more: the insert
// methods and the flush methods fail, and SetTimedFlushOptions changes
// nothing. An insert on another goroutine that overlaps the call either has
// its record sent by the close or fails; no record is accepted and then left
// unsent. Closing again sends nothing more.
//
// It returns an *InsertErrors, once the workers have stopped, if batches
// failed since the previous flush; see Flush. It logs the failure as well.
func (bi *BulkInserter) Close() error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.Close()
}

// Close is BulkInserter.Close.
func (bi *bulkInserter) Close() error {
	log := bi.logger().Sugar()
	log.Debug("Closing BulkInserter, flushing all remaining records...")
	bi.stopAccepting()
	start := time.Now()
	err := bi.flushBuffered()
	if err == nil {
		err = bi.waitForFlushedBatches(context.Background(), bi.flushes.cut())
	}
	bi.shutdownWorkers(true)
	// The failures since the previous flush, the final flush's among them,
	// and any of the batches other producers handed over meanwhile
	if err == nil {
		err = bi.takeFailures()
	}
	if err != nil {
		log.Error(ErrorMessage(err))
	}
	bi.logCloseSummary(time.Since(start))
	return err
}

// CloseWithTimeout hands every buffered record to the flush workers and
// waits up to timeout for every batch, then stops the workers, returning an
// *InsertErrors, as Close does, if batches failed since the previous
// flush. If the batches are not done in time, it fails ("Timeout waiting for
// <n> pending batches to complete after <timeout>. ...") and leaves the
// workers running to finish them, and their failures for the next close:
// call Close later to wait for them and stop the workers. The inserter
// accepts nothing more either way, as after Close.
func (bi *BulkInserter) CloseWithTimeout(timeout time.Duration) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.CloseWithTimeout(timeout)
}

// CloseWithTimeout is BulkInserter.CloseWithTimeout.
func (bi *bulkInserter) CloseWithTimeout(timeout time.Duration) error {
	bi.logger().Sugar().Debugf("Closing BulkInserter with timeout %v", timeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return bi.closeWithin(ctx, func(pending int64) error {
		bi.logger().Sugar().Warnf("Timeout waiting for %d pending batches after %v", pending, timeout)
		return NewError(KindConfig, fmt.Sprintf("Timeout waiting for %d pending batches to complete after %v. "+
			"Use close() without timeout to wait indefinitely.", pending, timeout))
	})
}

// CloseContext is CloseWithTimeout, bounded by ctx: when ctx ends first, it
// fails with an error wrapping ctx's, leaving the workers running.
func (bi *BulkInserter) CloseContext(ctx context.Context) error {
	defer runtime.KeepAlive(bi)
	return bi.bulkInserter.CloseContext(ctx)
}

// CloseContext is BulkInserter.CloseContext.
func (bi *bulkInserter) CloseContext(ctx context.Context) error {
	bi.logger().Debug("Closing BulkInserter")
	return bi.closeWithin(ctx, func(pending int64) error {
		return newErrorWithCause(KindConfig, fmt.Sprintf("Gave up waiting for %d pending batches to complete: %v. "+
			"Use Close() to wait indefinitely.", pending, ctx.Err()), ctx.Err())
	})
}

// closeWithin is CloseWithTimeout and CloseContext: gaveUp makes the error
// for ctx ending with pending batches left.
func (bi *bulkInserter) closeWithin(ctx context.Context, gaveUp func(pending int64) error) error {
	bi.stopAccepting()
	start := time.Now()
	// Not Flush: its wait has no bound
	if err := bi.flushBuffered(); err != nil {
		return err
	}
	if err := bi.waitForFlushedBatches(ctx, bi.flushes.cut()); err != nil {
		return gaveUp(bi.pendingBatches.Load())
	}
	bi.shutdownWorkers(false)
	err := bi.takeFailures()
	if err != nil {
		bi.logger().Error(ErrorMessage(err))
	}
	bi.logCloseSummary(time.Since(start))
	return err
}

// logCloseSummary logs what the inserter did, once closed.
func (bi *bulkInserter) logCloseSummary(elapsed time.Duration) {
	log := bi.logger().Sugar()
	if errorCount := bi.GetErrorCount(); errorCount > 0 {
		log.Debugf("BulkInserter closed: %d inserted, %d updated, %d failed (%d errors) in %v",
			bi.GetCountInserted(), bi.GetCountUpdated(), bi.GetFailedRecordCount(), errorCount, elapsed)
		return
	}
	log.Debugf("BulkInserter closed successfully: %d inserted, %d updated in %v",
		bi.GetCountInserted(), bi.GetCountUpdated(), elapsed)
}

// ============================================================================
// Errors, warnings and the DLQ
// ============================================================================

// DrainErrors returns the queued errors and empties the queue. The queue is
// unbounded: drain it.
func (bi *bulkInserter) DrainErrors() []InsertError {
	bi.errMu.Lock()
	defer bi.errMu.Unlock()
	errs := bi.errs
	bi.errs = nil
	return errs
}

// GetErrorCount returns the number of queued errors.
func (bi *bulkInserter) GetErrorCount() int {
	bi.errMu.Lock()
	defer bi.errMu.Unlock()
	return len(bi.errs)
}

// GetFailedRecordCount returns the number of records the queued errors
// count.
func (bi *bulkInserter) GetFailedRecordCount() int {
	bi.errMu.Lock()
	defer bi.errMu.Unlock()
	n := 0
	for i := range bi.errs {
		n += bi.errs[i].RecordCount
	}
	return n
}

// DrainWarnings returns the queued warnings and empties the queue. Each
// has the head node URL of the cluster its batch was sent to, and those of
// records that may already have been stored, the records.
func (bi *bulkInserter) DrainWarnings() []InsertWarning {
	bi.errMu.Lock()
	defer bi.errMu.Unlock()
	warnings := bi.warnings
	bi.warnings = nil
	return warnings
}

// GetWarningCount returns the number of queued warnings.
func (bi *bulkInserter) GetWarningCount() int {
	bi.errMu.Lock()
	defer bi.errMu.Unlock()
	return len(bi.warnings)
}

// GetDLQ returns the dead letter queue: each failure the error queue takes
// that has records, with them. It holds up to 100 unread; a failure arriving
// when it is full is logged and dropped from it, though not from the error
// queue. It is closed when the inserter is.
//
// Deprecated: use DrainErrors, which keeps every failure.
func (bi *bulkInserter) GetDLQ() <-chan FailedBatch { return bi.dlq }

// ============================================================================
// Timed flush
// ============================================================================

// GetFlushOptions returns the timed flush options, as GetTimedFlushOptions
// does.
func (bi *bulkInserter) GetFlushOptions() *FlushOptions { return bi.GetTimedFlushOptions() }

// GetTimedFlushOptions returns the timed flush options the inserter holds,
// the very ones it was given: a change made through them takes effect (see
// FlushOptions).
func (bi *bulkInserter) GetTimedFlushOptions() *FlushOptions {
	bi.timedMu.Lock()
	defer bi.timedMu.Unlock()
	return bi.flushOptions
}

// SetTimedFlushOptions replaces the timed flush options, nil restoring the
// defaults (no timed flush), and restarts the timed flush with them. A
// scheduled timed flush is stopped first, and a new one starts if the new
// interval is positive, its first run one interval from now. The inserter
// holds the options given.
//
// Once the inserter has been closed the call is refused: it changes nothing,
// the inserter keeps the options it had, and a warning is logged.
func (bi *BulkInserter) SetTimedFlushOptions(flushOptions *FlushOptions) {
	bi.bulkInserter.SetTimedFlushOptions(flushOptions)
	runtime.KeepAlive(bi)
}

// SetTimedFlushOptions is BulkInserter.SetTimedFlushOptions.
func (bi *bulkInserter) SetTimedFlushOptions(flushOptions *FlushOptions) {
	bi.timedMu.Lock()
	defer bi.timedMu.Unlock()
	// Read under timedMu, which a close holds to set it
	if bi.closing.Load() {
		bi.logger().Sugar().Warnf("BulkInserter for table '%s' is closed; the timed flush options were not changed",
			bi.tableName)
		return
	}
	if flushOptions == nil {
		flushOptions = NewDefaultFlushOptions()
	}
	bi.flushOptions = flushOptions
	if bi.timedStop != nil {
		close(bi.timedStop)
		bi.timedStop = nil
		bi.timedRunning.Store(false)
		bi.logger().Debug("Timed flush executor service terminated ...")
	}
	bi.startTimedFlushLocked(true)
}

// IsTimedFlushRunning reports whether a timed flush is scheduled.
func (bi *bulkInserter) IsTimedFlushRunning() bool { return bi.timedRunning.Load() }

// StopTimedFlush stops the timed flush; a run under way finishes.
func (bi *bulkInserter) StopTimedFlush() { bi.timedRunning.Store(false) }

// ============================================================================
// Getters
// ============================================================================

// GetKinetica returns the connection the inserter sends through.
func (bi *bulkInserter) GetKinetica() *Kinetica { return bi.kinetica }

// GetCountInserted returns the number of records inserted.
func (bi *bulkInserter) GetCountInserted() int64 { return bi.countInserted.Load() }

// GetCountUpdated returns the number of records that updated existing ones.
func (bi *bulkInserter) GetCountUpdated() int64 { return bi.countUpdated.Load() }

// GetTableName returns the table's name.
func (bi *bulkInserter) GetTableName() string { return bi.tableName }

// GetBatchSize returns the batch size.
func (bi *bulkInserter) GetBatchSize() int { return bi.batchSize }

// IsTableReplicated reports whether the table is replicated.
func (bi *bulkInserter) IsTableReplicated() bool { return bi.isTableReplicated }

// IsMultiHeadEnabled reports whether multi-head ingest is available.
func (bi *bulkInserter) IsMultiHeadEnabled() bool { return bi.routing.Load().multiHeadEnabled }

// IsUsingHeadNode reports whether records go to the head node: a replicated
// table, or multi-head unavailable.
func (bi *bulkInserter) IsUsingHeadNode() bool { return bi.routing.Load().useHeadNode }

// GetMaxRetries returns how many times a batch is re-sent to the same
// server.
func (bi *bulkInserter) GetMaxRetries() int { return int(bi.maxRetries.Load()) }

// SetMaxRetries sets how many times a batch is re-sent to the same server,
// for the batches sent from now on. A negative value is refused: "Max
// retries must not be negative."
func (bi *bulkInserter) SetMaxRetries(maxRetries int) error {
	if maxRetries < 0 {
		return NewError(KindConfig, "Max retries must not be negative.")
	}
	bi.maxRetries.Store(int64(maxRetries))
	return nil
}

// GetOptions returns a copy of the insert options sent with every batch,
// request_schema_str included.
func (bi *bulkInserter) GetOptions() map[string]string { return maps.Clone(bi.options) }

// GetJSONOptions returns the JSON options, nil for an inserter that was
// given none.
func (bi *bulkInserter) GetJSONOptions() *JSONOptions {
	if options := bi.jsonOptions.Load(); options != nil {
		copied := *options
		return &copied
	}
	return nil
}

// SetJSONOptions replaces the JSON options, which a JSON inserter reads for
// each record it is given. They do not make an inserter of other records a
// JSON one.
func (bi *bulkInserter) SetJSONOptions(jsonOptions JSONOptions) { bi.jsonOptions.Store(&jsonOptions) }

// IsReturnIndividualErrors reports whether stop-on-error mode can be
// triggered: return_individual_errors is "true", and error_handling is
// "abort" or, not given, allow_partial_batch is not "true".
func (bi *bulkInserter) IsReturnIndividualErrors() bool { return bi.returnIndividualErrors }

// GetBufferedRecordCount returns the number of records buffered and not yet
// handed to the flush workers. It takes no lock a producer would wait on.
func (bi *bulkInserter) GetBufferedRecordCount() int {
	n := 0
	for _, queue := range bi.routing.Load().queues {
		for i := range queue.stripes {
			n += int(queue.stripes[i].n.Load())
		}
	}
	return n
}

// GetInFlightRecordEstimate estimates the records in flight: the pending
// batches times the batch size.
func (bi *bulkInserter) GetInFlightRecordEstimate() int64 {
	return bi.pendingBatches.Load() * int64(bi.batchSize)
}

// GetPendingBatches returns the number of batches handed to the flush
// workers and not yet finished.
func (bi *bulkInserter) GetPendingBatches() int64 { return bi.pendingBatches.Load() }

// IsParallelSendsPerRank reports whether batches sharing a key may be sent
// at once, out of order; see BulkInserterOptions.ParallelSendsPerRank.
func (bi *bulkInserter) IsParallelSendsPerRank() bool { return bi.parallelSendsPerRank }

// GetMaxInFlightBatches returns the number of in-flight permits.
func (bi *bulkInserter) GetMaxInFlightBatches() int { return bi.maxInFlightBatches }

// GetAvailableInFlightPermits returns the number of free in-flight permits.
func (bi *bulkInserter) GetAvailableInFlightPermits() int { return cap(bi.permits) - len(bi.permits) }

// GetBackpressureMetrics returns the in-flight permits and batches.
func (bi *bulkInserter) GetBackpressureMetrics() BackpressureMetrics {
	pending := bi.pendingBatches.Load()
	inFlight := int(max(pending, 0))
	return BackpressureMetrics{
		MaxInFlightBatches: bi.maxInFlightBatches,
		AvailablePermits:   bi.GetAvailableInFlightPermits(),
		InFlightBatches:    inFlight,
		PendingBatches:     pending,
		UtilizationPct:     float64(inFlight) / float64(bi.maxInFlightBatches) * 100,
	}
}

// GetShardColumnCount returns the number of key columns records are routed
// by: the shard key's, or else the primary key's.
func (bi *bulkInserter) GetShardColumnCount() int { return len(bi.GetShardColumnNames()) }

// GetShardColumnNames returns the names of the key columns records are
// routed by.
func (bi *bulkInserter) GetShardColumnNames() []string {
	if bi.keyBuilder == nil || !bi.hasKey {
		return []string{}
	}
	return append([]string{}, bi.keyBuilder.ColumnNames()...)
}

// GetRoutingTableSize returns the number of shards of the shard mapping.
func (bi *bulkInserter) GetRoutingTableSize() int { return len(bi.routing.Load().routingTable) }

// GetWorkerCount returns the number of worker queues.
func (bi *bulkInserter) GetWorkerCount() int { return len(bi.routing.Load().queues) }

// GetNumClusterSwitches returns the number of times the connection has
// switched clusters.
func (bi *bulkInserter) GetNumClusterSwitches() int { return bi.kinetica.GetNumClusterSwitches() }

// GetHARingSize returns the number of clusters in the connection's HA ring.
func (bi *bulkInserter) GetHARingSize() int { return bi.kinetica.GetHARingSize() }

// GetCurrentHeadNodeURL returns the head node URL of the cluster the
// inserter last built for, or "".
func (bi *bulkInserter) GetCurrentHeadNodeURL() string {
	if u := bi.currentHeadNodeURL(); u != nil {
		return u.String()
	}
	return ""
}
