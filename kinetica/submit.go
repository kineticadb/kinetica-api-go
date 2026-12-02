package kinetica

// Sending requests: through the HA ring with failover, to the host manager,
// or straight to a URL, and reading the responses.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"

	"github.com/golang/snappy"
	"github.com/hamba/avro/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// MaxSnappyCompressionSize is the largest payload Snappy is asked to
// compress. Anything above it is sent uncompressed rather than failing.
const MaxSnappyCompressionSize = 1_840_700_241

// avroAPI decodes responses. Unlike hamba/avro's default, it reads strings
// and bytes of any size, as a response holding more than a mebibyte of
// records must be read. Requests are encoded with oneBlockAvroAPI, which
// writes each array and map as one block.
var avroAPI = avro.Config{MaxByteSliceSize: -1}.Freeze()

// Server messages that mean the cluster cannot serve requests, and so trigger
// a failover (the rest are in retry_rules.go). The
// server never sends "Connection refused", "Connection reset" or "Unexpected
// end of file from server" in a reply: those are the client's own transport
// errors, which the transport handles by what failed, so a reply is not
// matched against them.
const (
	dbOfflineErrorMessage       = "Kinetica is offline"
	dbExitingErrorMessage       = "Kinetica is exiting"
	dbShuttingDownErrorMessage  = "System shutting down"
	dbDrainingHAQErrorMessage   = "Unavailable: Draining HA queue"
	dbSystemLimitedErrorMessage = "system-limited-fatal"
	dbQPDownErrorMessage        = "Query planner is not running"
)

// wrapperResponse is the envelope every response comes in.
type wrapperResponse struct {
	status  string
	message string
	data    []byte
}

// decodeWrapper decodes the response envelope {status, message, schema,
// data}.
func decodeWrapper(body []byte) (*wrapperResponse, error) {
	at := 0
	field := func() ([]byte, error) {
		length, n := binary.Varint(body[at:])
		if n <= 0 {
			return nil, errors.New("unexpected end of input reading a length")
		}
		at += n
		if length < 0 || length > int64(len(body)-at) {
			return nil, fmt.Errorf("invalid length %d with %d bytes left", length, len(body)-at)
		}
		value := body[at : at+int(length)]
		at += int(length)
		return value, nil
	}
	status, err := field()
	if err != nil {
		return nil, err
	}
	message, err := field()
	if err != nil {
		return nil, err
	}
	if _, err := field(); err != nil { // schema
		return nil, err
	}
	data, err := field()
	if err != nil {
		return nil, err
	}
	return &wrapperResponse{status: string(status), message: string(message), data: data}, nil
}

// interpretResponse interprets a response, returning its envelope or the
// error it amounts to.
//
// The error kind decides what happens next: KindExit (an exit) and KindHTTP
// (a submit failure) fail over to another cluster; KindUnauthorized and
// KindAPI are reported to the caller.
//
//   - A text body (an HTML page from a proxy, say) is decided as an Avro
//     ERROR is, with the start of the body as its message. It is never an
//     answer, so one that does not fail over is reported, whatever its
//     status.
//   - An Avro ERROR is decided by its message, then its status: a server
//     state, a rank that failed while handling the request, any other 500, and
//     a 502, 503 or 504 that the transport's re-sends did not get past, are
//     exits; a request sent to the wrong host manager and any other ERROR are
//     reported.
//   - A reply that is reported is unauthorized with a 401 or a 403, and an
//     API error otherwise: another cluster would give the same answer.
//   - A 204 or a 304, a status that carries no body, is reported.
//   - A body that is not a valid response is a submit failure, an empty one
//     included, whatever the status but a 401 or a 403, which is
//     unauthorized.
//
// Every error carries rawURL as its URL.
func interpretResponse(rawURL string, resp *rawResponse, logger *zap.Logger) (_ *wrapperResponse, err error) {
	defer func() { err = withRequestURL(err, rawURL) }()
	status, reason := resp.status, resp.reason

	if isTextReply(resp) {
		message, description := textReplyMessage(resp.body), textReplyDescription(status, reason)
		if classifyReply(status, reason, message) != replyReport {
			logger.Sugar().Debugf("Returning a server exit from %s; response_code: %d; response message: %s", rawURL, status, reason)
			return nil, NewError(KindExit, description)
		}
		logger.Sugar().Debugf("Reporting a text reply from %s; response_code: %d; response message: %s", rawURL, status, reason)
		return nil, reportedReply(status, reason, description)
	}

	// A status that carries no body is not an answer, and says nothing that
	// another cluster would say differently
	if status == 204 || status == 304 {
		return nil, reportedReply(status, reason, noBodyDescription(status, reason))
	}

	// A body that does not decode is a submit failure, which fails over;
	// note that this includes a response this client cannot read.
	wrapper, err := decodeWrapper(resp.body)
	if err != nil {
		if isUnauthorizedStatus(status) {
			return nil, reportedReply(status, reason, "")
		}
		return nil, newErrorWithCause(KindHTTP, "Wrapper decode failed: "+err.Error(), err)
	}
	if wrapper.status != "ERROR" {
		if isUnauthorizedStatus(status) {
			return nil, reportedReply(status, reason, "")
		}
		return wrapper, nil
	}
	message := wrapper.message
	if classifyReply(status, reason, message) == replyReport {
		logger.Sugar().Debugf("Throwing Kinetica error from %s; response_code: %d; message: %s", rawURL, status, message)
		return nil, reportedReply(status, reason, message)
	}
	logger.Sugar().Debugf("Returning a server exit from %s; response_code: %d; message: %s", rawURL, status, message)
	// The words for the exits the client has always named
	switch {
	case status == 400 && strings.Contains(message, dbShuttingDownErrorMessage):
		return nil, NewError(KindExit, "Kinetica shutting down")
	case status == 400 && strings.Contains(message, dbDrainingHAQErrorMessage):
		return nil, NewError(KindExit, "Draining HA message queue")
	case containsAny(message, dbExitingErrorMessage, dbSystemLimitedErrorMessage, dbOfflineErrorMessage, dbQPDownErrorMessage):
		return nil, NewError(KindExit, message)
	case status == 502 || status == 503:
		return nil, NewError(KindExit, "Cluster may be stopped or suspended: "+message)
	}
	return nil, NewError(KindExit, message)
}

// isUnauthorizedStatus reports whether status says the request was not
// authorized: a 401 or a 403.
func isUnauthorizedStatus(status int) bool {
	return status == 401 || status == 403
}

// reportedReply returns the error for a reply that rejects the request and is
// reported to the caller, without failing over: an unauthorized error for a
// 401 or a 403, and otherwise an API error saying description.
func reportedReply(status int, reason, description string) error {
	if isUnauthorizedStatus(status) {
		return NewError(KindUnauthorized, fmt.Sprintf("Server response status: %d : %s", status, reason))
	}
	return NewError(KindAPI, description)
}

// textReplyDescription returns the words a text reply fails with: its reason
// phrase for a server error, and otherwise a note that it could not be read.
func textReplyDescription(status int, reason string) string {
	if status >= 500 {
		return reason
	}
	return fmt.Sprintf("Cannot parse response from server: '%s'; status code: %d", reason, status)
}

// noBodyDescription returns the words a reply with no body fails with.
func noBodyDescription(status int, reason string) string {
	return fmt.Sprintf("Server returned HTTP %d (%s) with no response body", status, reason)
}

// containsAny reports whether s contains any of substrings.
func containsAny(s string, substrings ...string) bool {
	for _, sub := range substrings {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// readResponse reads a response: classifies it (see interpretResponse), then
// decodes its payload into resp. A payload that does not decode is a submit
// failure, so it fails over like a wrapper that does not.
func readResponse(rawURL string, raw *rawResponse, responseSchema avro.Schema, resp any, logger *zap.Logger) error {
	wrapper, err := interpretResponse(rawURL, raw, logger)
	if err != nil {
		return err
	}
	if err := avroAPI.Unmarshal(responseSchema, wrapper.data, resp); err != nil {
		return withRequestURL(newErrorWithCause(KindHTTP, "Payload decode failed: "+err.Error(), err), rawURL)
	}
	return nil
}

// isFailoverError reports whether err is one the HA ring fails over on: the
// server is exiting or unavailable (KindExit), could not be reached
// (KindConnection), or answered unreadably (KindHTTP). It looks at the
// outermost error only, which says what happened to the request (see KindOf).
func isFailoverError(err error) bool {
	switch KindOf(err) {
	case KindExit, KindConnection, KindHTTP:
		return true
	}
	return false
}

// submitRequest sends a request to endpoint on the cluster in use, failing
// over through the HA ring, and decodes the response into resp.
//
//   - An API error goes back to the caller at once.
//   - An exit, connection or HTTP error switches to the next usable cluster
//     and sends again; when no cluster is left, or failover is disabled, it
//     goes back as a connection error naming both failures. If the poller
//     failed the connection back during the attempt, to a cluster the request
//     has not failed on, the request is sent there instead, and goes on from
//     there as from its start (see failedBackSince).
//   - Any other error goes back at once, and so does any error once the
//     caller's context has ended.
//
// Note what failing over on an HTTP error implies for writes: it can come
// after the server has applied the request (the body failed to arrive, say),
// so a non-idempotent request such as /insert/records may be applied twice,
// once on each cluster.
func (kinetica *Kinetica) submitRequest(ctx context.Context, endpoint string, requestSchema, responseSchema avro.Schema,
	req, resp any, compress bool) error {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.submitRequest()",
		trace.WithAttributes(attribute.String("endpoint", endpoint)))
	defer span.End()
	log := kinetica.log().Sugar()

	current := kinetica.getURL()
	if current == nil {
		err := NewError(KindConnection, "No URL available")
		recordSpanError(span, err)
		return err
	}
	originalURL := current
	// The clusters the request has failed on
	var failed []*url.URL

	for {
		// Where the connection is before this attempt: its switch count is
		// the baseline for switchURL's arithmetic
		start := clusterPositionOf(kinetica)
		// Each attempt decodes into a cleared response, so that nothing an
		// earlier attempt half-decoded is left in it
		resetResponse(resp)
		err := kinetica.submitRequestRaw(ctx, trimmedURL(current)+endpoint, requestSchema, responseSchema, req, resp, compress)
		if err == nil {
			return nil
		}

		switch KindOf(err) {
		case KindAPI:
			// API errors are server-side errors; don't fail over
			log.Debugf("Got Kinetica error, so propagating: %s", ErrorMessage(err))
			recordSpanError(span, err)
			return err
		case KindExit, KindConnection:
			// An exit, or a connection failure, which is handled as one
			log.Warnf("Got a server exit when trying endpoint %s at %s: %s; switch URL...", endpoint, current, ErrorMessage(err))
		case KindHTTP:
			// A submit failure
			log.Warnf("Got an HTTP error when trying endpoint %s at %s: %s; switch URL...", endpoint, current, ErrorMessage(err))
		default:
			// Other errors (Avro, Config, ...) don't fail over
			log.Debugf("Got Kinetica error, so propagating: %s", ErrorMessage(err))
			recordSpanError(span, err)
			return err
		}

		// A caller that has given up is not failed over for
		if ctx.Err() != nil {
			recordSpanError(span, err)
			return err
		}

		failed = append(failed, current)
		if back := kinetica.failedBackSince(start, failed); back != nil {
			log.Debugf("Failed back to %s while the request was at %s; sending it there", back, current)
			current, originalURL = back, back
			continue
		}
		switched, switchErr := kinetica.switchURL(ctx, originalURL, start.switches)
		if switchErr != nil {
			if kind := KindOf(switchErr); kind == KindHAUnavailable || kind == KindFailoverDisabled {
				switchErr = failedEverywhere(ErrorMessage(err)+"; "+ErrorMessage(switchErr), err)
			}
			recordSpanError(span, switchErr)
			return switchErr
		}
		log.Debugf("Switched to %s", switched)
		current = switched
	}
}

// resetResponse sets the value resp points to back to its zero value. A
// resp that is not a non-nil pointer is left alone.
func resetResponse(resp any) {
	v := reflect.ValueOf(resp)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	v.Elem().Set(reflect.Zero(v.Elem().Type()))
}

// endSpan ends span, first recording *err on it if the call failed. A
// method that opens a span defers it with its named error result.
func endSpan(span trace.Span, err *error) {
	if *err != nil {
		recordSpanError(span, *err)
	}
	span.End()
}

// recordSpanError records a failed request on its span.
func recordSpanError(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// submitRequestToHM sends a request to the host manager of the cluster in
// use: once, with no failover.
//
// The host manager endpoints (/admin/add/host, /admin/alter/host,
// /admin/remove/host, /admin/show/alerts and /admin/switchover) come through
// here. They name hosts and ranks within the cluster they are sent to, so a
// failure goes back to the caller rather than replaying the operation on
// another cluster.
func (kinetica *Kinetica) submitRequestToHM(ctx context.Context, endpoint string, requestSchema, responseSchema avro.Schema,
	req, resp any) error {
	hostManagerURL := kinetica.getHmURL()
	if hostManagerURL == nil {
		return NewError(KindConnection, "No URL available")
	}
	return kinetica.submitRequestRaw(ctx, trimmedURL(hostManagerURL)+endpoint, requestSchema, responseSchema, req, resp, false)
}

// submitRequestRaw sends a request straight to fullURL, the endpoint path
// included, with no failover, and decodes the response into resp. It is used
// by submitRequest, and by the multi-head objects that route by rank.
//
// The payload is Snappy-compressed only when the endpoint opts in (compress),
// UseSnappy is set, and the payload is small enough; only /insert/records
// and /update/records opt in.
func (kinetica *Kinetica) submitRequestRaw(ctx context.Context, fullURL string, requestSchema, responseSchema avro.Schema,
	req, resp any, compress bool) error {
	// Each array and map is written as one block
	body, err := oneBlockAvroAPI.Marshal(requestSchema, req)
	if err != nil {
		return newErrorWithCause(KindAvro, "Request encode failed: "+err.Error(), err)
	}
	body, snappyCompressed := kinetica.compressRequestBody(body, compress)
	logTrace(kinetica.log(), "Submitting request to %s; payload size: %d bytes (snappy=%t)", fullURL, len(body), snappyCompressed)
	return kinetica.submitEncodedRequestRaw(ctx, fullURL, body, snappyCompressed, responseSchema, resp)
}

// compressRequestBody prepares an encoded request body for sending, as
// submitRequestRaw does: Snappy-compressed when the endpoint opts in,
// UseSnappy is set and the payload is small enough, and as it is otherwise.
// It returns the body and whether it was compressed. A caller with a large
// body may run this on a goroutine of its own, then send the result, perhaps
// more than once, with submitEncodedRequestRaw.
func (kinetica *Kinetica) compressRequestBody(body []byte, endpointCompresses bool) ([]byte, bool) {
	if endpointCompresses && kinetica.useSnappy && kinetica.isSnappyCompressible(len(body)) {
		return snappy.Encode(nil, body), true
	}
	return body, false
}

// isSnappyCompressible reports whether a payload of requestSize bytes can be
// Snappy-compressed: one over MaxSnappyCompressionSize cannot, and is sent
// uncompressed, with a warning the first time and a debug message after that.
func (kinetica *Kinetica) isSnappyCompressible(requestSize int) bool {
	if requestSize <= MaxSnappyCompressionSize {
		return true
	}
	if !kinetica.didSnappyCompressionSizeWarning.Swap(true) {
		kinetica.log().Sugar().Warnf("Snappy compression enabled, but data size <%d> exceeds compressible limit <%d>.  "+
			"This and any future data above the limit will be sent uncompressed.", requestSize, MaxSnappyCompressionSize)
	} else {
		kinetica.log().Sugar().Debugf("Snappy compression enabled, but data size <%d> exceeds compressible limit <%d>.  "+
			"This data will be sent uncompressed.", requestSize, MaxSnappyCompressionSize)
	}
	return false
}

// submitEncodedRequestRaw sends a request body that is already encoded, and
// Snappy-compressed if snappyCompressed, straight to fullURL with no
// failover, and reads the response as submitRequestRaw does.
func (kinetica *Kinetica) submitEncodedRequestRaw(ctx context.Context, fullURL string, body []byte, snappyCompressed bool,
	responseSchema avro.Schema, resp any) error {
	contentType := contentTypeAvro
	if snappyCompressed {
		contentType = contentTypeSnappy
	}
	raw, err := kinetica.transport.post(ctx, false, fullURL, body, contentType, kinetica.headers.requestHeaders())
	if err != nil {
		return err
	}
	kinetica.traceResponse(ctx, raw)
	if err := readResponse(fullURL, raw, responseSchema, resp, kinetica.log()); err != nil {
		return err
	}
	kinetica.noteSessionUsed(resp)
	return nil
}

// traceResponse records a response in the request's span when TraceHTTP is
// set.
func (kinetica *Kinetica) traceResponse(ctx context.Context, raw *rawResponse) {
	if !kinetica.traceHTTP {
		return
	}
	trace.SpanFromContext(ctx).AddEvent("Response Info:", trace.WithAttributes(
		attribute.Int("Status Code: ", raw.status),
		attribute.String("Reason: ", raw.reason),
		attribute.String("Content Type: ", raw.contentType),
		attribute.Int("Body Size: ", len(raw.body)),
	))
}

// postJSONRaw sends a POST with a JSON body, or with none for a nil json,
// straight to fullURL with no failover, and returns the response whatever
// its status; failures are classified as submitRequestRaw classifies them.
func (kinetica *Kinetica) postJSONRaw(ctx context.Context, fullURL string, json *string) (*rawResponse, error) {
	if json == nil {
		return kinetica.transport.post(ctx, false, fullURL, nil, "", kinetica.headers.requestHeaders())
	}
	return kinetica.transport.post(ctx, false, fullURL, []byte(*json), contentTypeJSON, kinetica.headers.requestHeaders())
}

// submitRequestToURL sends a discovery request to ep at u, uncompressed,
// with no failover. A fast request goes through the fast client. The
// response is read as any other: only a 401 or a 403 is unauthorized, and
// an API error is an API error whatever it says.
func (kinetica *Kinetica) submitRequestToURL(ctx context.Context, u *url.URL, ep *endpoint, req, resp any, fast bool) error {
	fullURL := trimmedURL(u) + ep.path
	body, err := oneBlockAvroAPI.Marshal(ep.requestSchema(), req)
	if err != nil {
		return newErrorWithCause(KindAvro, "Request encode failed: "+err.Error(), err)
	}
	raw, err := kinetica.transport.post(ctx, fast, fullURL, body, contentTypeAvro, kinetica.headers.requestHeaders())
	if err != nil {
		return err
	}
	wrapper, err := interpretResponse(fullURL, raw, kinetica.log())
	if err != nil {
		return err
	}
	if err := avroAPI.Unmarshal(ep.responseSchema(), wrapper.data, resp); err != nil {
		return withRequestURL(newErrorWithCause(KindHTTP, "Payload decode failed: "+err.Error(), err), fullURL)
	}
	// A quick check's answer is not looked at
	if !fast {
		kinetica.noteSessionUsed(resp)
	}
	return nil
}
